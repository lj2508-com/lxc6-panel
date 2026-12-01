// WebSSH：浏览器内直接进容器 shell
//
// 不引入任何第三方依赖：
//   - 自己实现最小 RFC6455 WebSocket（握手 + 帧编解码）
//   - 用宿主 script(1) 给 lxc-attach 分配 pty，得到正常的交互式 shell
//
// 协议：
//   浏览器 → 服务端  binary 帧 = 键盘输入
//   服务端 → 浏览器  binary 帧 = 终端输出
package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const wsMagic = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsConn 极简 WebSocket 连接（服务端侧）
type wsConn struct {
	conn   io.ReadWriteCloser
	rw     *bufio.ReadWriter
	wmu    sync.Mutex
	closed bool
}

// acceptKey 计算 Sec-WebSocket-Accept
func acceptKey(key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(key + wsMagic))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// handshake 完成 101 升级
func wsHandshake(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, fmt.Errorf("缺少 Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("不支持连接劫持")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, rw: rw}, nil
}

// readFrame 读一帧，返回 opcode 与 payload
func (c *wsConn) readFrame() (byte, []byte, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c.rw, hdr); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		b := make([]byte, 2)
		if _, err := io.ReadFull(c.rw, b); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(b))
	case 127:
		b := make([]byte, 8)
		if _, err := io.ReadFull(c.rw, b); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(b)
	}
	if length > 4<<20 { // 4MB 上限，防止恶意大帧
		return 0, nil, fmt.Errorf("帧过大: %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.rw, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(c.rw, payload); err != nil {
			return 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

// writeFrame 写一帧（服务端不掩码）
func (c *wsConn) writeFrame(opcode byte, data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return fmt.Errorf("连接已关闭")
	}
	buf := make([]byte, 0, len(data)+10)
	buf = append(buf, 0x80|opcode)
	switch {
	case len(data) < 126:
		buf = append(buf, byte(len(data)))
	case len(data) <= 0xffff:
		buf = append(buf, 126, byte(len(data)>>8), byte(len(data)))
	default:
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, uint64(len(data)))
		buf = append(buf, 127)
		buf = append(buf, b...)
	}
	buf = append(buf, data...)
	_, err := c.conn.Write(buf)
	return err
}

func (c *wsConn) close() {
	c.wmu.Lock()
	if c.closed {
		c.wmu.Unlock()
		return
	}
	c.closed = true
	c.wmu.Unlock()
	_ = c.conn.Close()
}

// termSize 终端初始尺寸（xterm 前端会自己排版，这里给 shell 一个合理默认值）
const (
	termCols = 100
	termRows = 30
)

// handleWSTerm 处理 /api/ws/term?name=<容器>
func handleWSTerm(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if !validName(name) {
		http.Error(w, "容器名不合法", http.StatusBadRequest)
		return
	}
	if !containerExists(name) {
		http.Error(w, "容器不存在", http.StatusNotFound)
		return
	}

	ws, err := wsHandshake(w, r)
	if err != nil {
		return
	}
	defer ws.close()

	// 用 script(1) 包一层，让 lxc-attach 拿到真正的 pty
	shellCmd := fmt.Sprintf(
		"stty rows %d cols %d 2>/dev/null; exec /bin/sh -l", termRows, termCols)
	cmd := exec.Command("script", "-qfec",
		"lxc-attach -n "+name+" -- /bin/sh -c "+shellQuote(shellCmd), "/dev/null")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = ws.writeFrame(0x1, []byte("启动失败: "+err.Error()))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = ws.writeFrame(0x1, []byte("启动失败: "+err.Error()))
		return
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		_ = ws.writeFrame(0x1, []byte("启动失败: "+err.Error()))
		return
	}

	// 浏览器 → 容器
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			op, data, err := ws.readFrame()
			if err != nil {
				return
			}
			switch op {
			case 0x2, 0x0: // binary / continuation
				if len(data) > 0 {
					if _, err := stdin.Write(data); err != nil {
						return
					}
				}
			case 0x1: // text：忽略（前端不发文本）
			case 0x8: // close
				return
			case 0x9: // ping
				_ = ws.writeFrame(0xA, data)
			}
		}
	}()

	// 容器 → 浏览器
	buf := make([]byte, 8192)
	for {
		n, rerr := stdout.Read(buf)
		if n > 0 {
			if err := ws.writeFrame(0x2, buf[:n]); err != nil {
				break
			}
		}
		if rerr != nil {
			break
		}
	}

	_ = stdin.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	<-done
	_ = ws.writeFrame(0x8, []byte{})
}

// shellQuote 单引号转义，用于安全拼接 shell 命令
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// containerExists 判断容器配置是否存在
func containerExists(name string) bool {
	if !validName(name) {
		return false
	}
	_, err := exec.Command("lxc-info", "-n", name, "-sH").Output()
	if err != nil {
		// 容器可能已停止，改用配置文件判断
	}
	out, e2 := exec.Command("test", "-f", *lxcDir+"/"+name+"/config").CombinedOutput()
	_ = out
	return e2 == nil
}
