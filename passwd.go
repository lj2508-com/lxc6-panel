// 容器 root 密码管理：生成、查看、重置
//
// 密码保存在容器目录下的 webmgr.meta（0600），容器内 /etc/shadow 同步更新。
// Alpine minirootfs 默认 root 密码是 "*"（锁定），无法登录 —— 本模块解决的就是这个问题。
package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const passMetaFile = "webmgr.meta"

// 去掉易混淆字符（0/O、1/l/I），避免手抄出错
const passAlphabet = "abcdefghijkmnpqrstuvwxyz23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

func passMetaPath(name string) string {
	return filepath.Join(*lxcDir, name, passMetaFile)
}

// readContainerPassword 从元数据文件读取密码（未设置返回空串）
func readContainerPassword(name string) string {
	for _, line := range strings.Split(readFile(passMetaPath(name)), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "PASSWORD=") {
			return strings.TrimPrefix(line, "PASSWORD=")
		}
	}
	return ""
}

// saveContainerPassword 写入元数据（0600，仅 root 可读）
func saveContainerPassword(name, pass string) error {
	p := passMetaPath(name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	content := "# webmgr 容器元数据，请勿手动修改\nPASSWORD=" + pass + "\n"
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		return err
	}
	return os.Chmod(p, 0600)
}

// genPassword 生成 16 位随机密码
func genPassword() string {
	b := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		// 极端情况下退化为时间熵
		for i := range b {
			b[i] = byte(time.Now().UnixNano() >> (uint(i) * 3))
		}
	}
	out := make([]byte, 16)
	for i, v := range b {
		out[i] = passAlphabet[int(v)%len(passAlphabet)]
	}
	return string(out)
}

// chrootSetPassword 在已挂载的 rootfs 上设置 root 密码
// 密码通过 stdin 传给 chpasswd，不出现在进程参数里
func chrootSetPassword(rootfs, pass string) (string, error) {
	cmd := exec.Command("chroot", rootfs, "chpasswd")
	cmd.Stdin = strings.NewReader("root:" + pass + "\n")
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		return msg, fmt.Errorf("chroot chpasswd 失败: %s %s", err, msg)
	}
	return msg, nil
}

// setContainerPassword 设置容器 root 密码并保存到元数据
// 运行中：走 lxc-attach；已停止：临时挂载 rootfs 后 chroot
func setContainerPassword(name, pass string) (string, error) {
	state := runShort(3*time.Second, "lxc-info", "-n", name, "-sH")

	if state == "RUNNING" {
		cmd := exec.Command("lxc-attach", "-n", name, "--", "chpasswd")
		cmd.Stdin = strings.NewReader("root:" + pass + "\n")
		out, err := cmd.CombinedOutput()
		msg := strings.TrimSpace(string(out))
		if err != nil {
			return msg, fmt.Errorf("容器内 chpasswd 失败: %s %s", err, msg)
		}
		if err := saveContainerPassword(name, pass); err != nil {
			return "密码已设置，但保存到元数据失败: " + err.Error(), err
		}
		return "已通过 lxc-attach 设置", nil
	}

	// 已停止：挂载镜像 → chroot → 卸载
	rootfs := filepath.Join(*lxcDir, name, "rootfs")
	raw := rootfs + ".raw"
	if _, err := os.Stat(raw); err != nil {
		return "", fmt.Errorf("镜像不存在: %s", raw)
	}
	if err := os.MkdirAll(rootfs, 0755); err != nil {
		return "", err
	}
	if isMountpoint(rootfs) {
		runShort(10*time.Second, "umount", rootfs)
	}
	if out := runShort(20*time.Second, "mount", "-o", "loop", raw, rootfs); out != "" && !isMountpoint(rootfs) {
		return "挂载失败: " + out, fmt.Errorf("mount 失败: %s", out)
	}
	defer runShort(15*time.Second, "umount", rootfs)

	msg, err := chrootSetPassword(rootfs, pass)
	if err != nil {
		return msg, err
	}
	if err := saveContainerPassword(name, pass); err != nil {
		return "密码已设置，但保存到元数据失败: " + err.Error(), err
	}
	return "已通过挂载镜像设置", nil
}

// passwdReq 密码操作请求
type passwdReq struct {
	Name     string `json:"name"`
	Action   string `json:"action"`   // reset（生成新密码）| set（指定密码）
	Password string `json:"password"` // set 时使用
}

func handlePasswd(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	reply := func(ok bool, msg string, extra map[string]any) {
		m := map[string]any{"ok": ok, "message": msg}
		if !ok {
			m["error"] = msg
		}
		for k, v := range extra {
			m[k] = v
		}
		_ = json.NewEncoder(w).Encode(m)
	}

	// GET：按需返回密码（前端点「复制密码」时才取，避免密码常驻列表接口）
	if r.Method == http.MethodGet {
		gname := strings.TrimSpace(r.URL.Query().Get("name"))
		if !validName(gname) {
			w.WriteHeader(http.StatusBadRequest)
			reply(false, "容器名不合法", nil)
			return
		}
		if _, err := os.Stat(filepath.Join(*lxcDir, gname, "config")); err != nil {
			w.WriteHeader(http.StatusNotFound)
			reply(false, "容器不存在: "+gname, nil)
			return
		}
		pw := readContainerPassword(gname)
		if pw == "" {
			w.WriteHeader(http.StatusNotFound)
			reply(false, "该容器还没有设置密码，请先点「生成密码」", nil)
			return
		}
		reply(true, "ok", map[string]any{"password": pw})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		reply(false, "method not allowed", nil)
		return
	}
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	var req passwdReq
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		reply(false, "请求格式错误", nil)
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validName(name) {
		w.WriteHeader(http.StatusBadRequest)
		reply(false, "容器名不合法", nil)
		return
	}
	if _, err := os.Stat(filepath.Join(*lxcDir, name, "config")); err != nil {
		w.WriteHeader(http.StatusNotFound)
		reply(false, "容器不存在: "+name, nil)
		return
	}

	var pass string
	switch strings.TrimSpace(req.Action) {
	case "reset", "":
		pass = genPassword()
	case "set":
		pass = strings.TrimSpace(req.Password)
		if len(pass) < 6 {
			w.WriteHeader(http.StatusBadRequest)
			reply(false, "密码至少 6 位", nil)
			return
		}
	default:
		w.WriteHeader(http.StatusBadRequest)
		reply(false, "未知操作: "+req.Action, nil)
		return
	}

	how, err := setContainerPassword(name, pass)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		reply(false, "设置密码失败: "+err.Error(), map[string]any{"how": how})
		return
	}
	reply(true, "密码已更新（"+how+"）", map[string]any{
		"name":     name,
		"password": pass,
	})
}

// validName 复用创建时的命名规则（create.go 的 nameRe）
func validName(s string) bool { return nameRe.MatchString(s) }
