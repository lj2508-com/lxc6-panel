// 容器内 SSH 服务：可选安装 openssh，允许 root 密码登录
//
// 说明：容器 IPv6 是公网直通的，装好 SSH 后 22 端口对全网开放。
// 因此这个功能默认关闭，必须由用户在创建时勾选，或事后在面板手动安装。
package main

import (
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

// sshd 相关常量
const (
	sshSSHD     = "/usr/sbin/sshd"
	sshPort     = "22"
	sshInittab  = `::respawn:/usr/sbin/sshd -D -e`
	sshMetaLine = "SSH=1"
)

// containerSSH 是否已安装 SSH（读元数据）
func containerSSH(name string) bool {
	for _, line := range strings.Split(readFile(passMetaPath(name)), "\n") {
		if strings.TrimSpace(line) == sshMetaLine {
			return true
		}
	}
	return false
}

// appendMeta 向容器元数据追加/更新一行
func appendMeta(name, line string) error {
	p := passMetaPath(name)
	cur := readFile(p)
	if cur == "" {
		cur = "# webmgr 容器元数据，请勿手动修改\n"
	}
	var out []string
	key := strings.SplitN(line, "=", 2)[0]
	replaced := false
	for _, l := range strings.Split(strings.TrimRight(cur, "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), key+"=") {
			if !replaced {
				out = append(out, line)
				replaced = true
			}
			continue
		}
		out = append(out, l)
	}
	if !replaced {
		out = append(out, line)
	}
	if err := os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0600); err != nil {
		return err
	}
	return os.Chmod(p, 0600)
}

// removeMetaLine 从元数据删除某键
func removeMetaLine(name, key string) error {
	p := passMetaPath(name)
	cur := readFile(p)
	if cur == "" {
		return nil
	}
	var out []string
	for _, l := range strings.Split(strings.TrimRight(cur, "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), key+"=") {
			continue
		}
		out = append(out, l)
	}
	if err := os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0600); err != nil {
		return err
	}
	return os.Chmod(p, 0600)
}

// attach 在容器内执行命令，返回输出
func attach(name string, timeout time.Duration, script string) (string, error) {
	cmd := exec.Command("lxc-attach", "-n", name, "--", "/bin/sh", "-c", script)
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		return msg, fmt.Errorf("%s: %s", err, msg)
	}
	return msg, nil
}

// installSSH 在容器里安装并启动 openssh，允许 root 密码登录
func installSSH(name string) (steps []string, password string, err error) {
	if st := runShort(3*time.Second, "lxc-info", "-n", name, "-sH"); st != "RUNNING" {
		return steps, "", fmt.Errorf("容器未运行（需要运行中才能安装 SSH），当前状态: %s", st)
	}

	// 1) 确保 root 有密码（否则 SSHD 会拒绝密码登录）
	pass := readContainerPassword(name)
	if pass == "" {
		steps = append(steps, "生成 root 登录密码")
		pass = genPassword()
		if _, e := setContainerPassword(name, pass); e != nil {
			return steps, "", fmt.Errorf("设置 root 密码失败: %v", e)
		}
	} else {
		steps = append(steps, "复用已有 root 密码")
	}

	// 2) 安装 openssh
	steps = append(steps, "安装 openssh（apk）")
	if out, e := attach(name, 180*time.Second,
		"apk add --no-cache openssh 2>&1 | tail -3"); e != nil {
		return steps, pass, fmt.Errorf("安装 openssh 失败: %v (%s)", e, out)
	}

	// 3) 生成 host key + 配置允许密码登录
	steps = append(steps, "生成 host key 并配置 sshd")
	cfg := `
mkdir -p /run/sshd
ssh-keygen -A >/dev/null 2>&1
f=/etc/ssh/sshd_config
if grep -q '^#*PermitRootLogin' "$f"; then
  sed -i 's/^#*PermitRootLogin.*/PermitRootLogin yes/' "$f"
else
  echo 'PermitRootLogin yes' >> "$f"
fi
if grep -q '^#*PasswordAuthentication' "$f"; then
  sed -i 's/^#*PasswordAuthentication.*/PasswordAuthentication yes/' "$f"
else
  echo 'PasswordAuthentication yes' >> "$f"
fi
echo ===
/usr/sbin/sshd -t 2>&1 && echo CONFIG_OK
`
	out, e := attach(name, 60*time.Second, cfg)
	if e != nil || !strings.Contains(out, "CONFIG_OK") {
		return steps, pass, fmt.Errorf("sshd 配置校验失败: %v (%s)", e, out)
	}

	// 4) 写入 inittab，让容器重启后自动拉起
	steps = append(steps, "设置开机自启（inittab respawn）")
	if _, e := attach(name, 30*time.Second,
		"grep -q 'usr/sbin/sshd' /etc/inittab || echo "+shellQuote(sshInittab)+" >> /etc/inittab"); e != nil {
		steps = append(steps, "inittab 写入失败（不影响当前运行）")
	}

	// 5) 启动 sshd（已在跑则重启）
	steps = append(steps, "启动 sshd")
	// 注意：必须用 pkill -x（精确进程名），否则 -f 会匹配到执行本命令的 shell 自身
	_, _ = attach(name, 30*time.Second, "pkill -x sshd 2>/dev/null; sleep 0.3; true")
	_, _ = attach(name, 30*time.Second, "/usr/sbin/sshd")
	time.Sleep(700 * time.Millisecond)
	out2, _ := attach(name, 20*time.Second, "ps -ef 2>/dev/null | grep -c '[s]shd'; netstat -tln 2>/dev/null | grep -c ':22 '")
	if !strings.Contains(strings.TrimSpace(out2), "1") && strings.TrimSpace(out2) == "0" {
		return steps, pass, fmt.Errorf("sshd 启动失败（输出: %s）", strings.TrimSpace(out2))
	}

	if err := appendMeta(name, sshMetaLine); err != nil {
		steps = append(steps, "元数据写入失败: "+err.Error())
	} else {
		steps = append(steps, "已记录到 webmgr.meta")
	}
	return steps, pass, nil
}

// uninstallSSH 停止并卸载 sshd
func uninstallSSH(name string) (steps []string, err error) {
	steps = append(steps, "停止 sshd")
	_, _ = attach(name, 20*time.Second, "pkill -x sshd 2>/dev/null; true")

	steps = append(steps, "移除 inittab 自启项")
	_, _ = attach(name, 20*time.Second,
		"sed -i '/usr\\/sbin\\/sshd/d' /etc/inittab 2>/dev/null; true")

	if err := removeMetaLine(name, "SSH"); err != nil {
		steps = append(steps, "元数据更新失败: "+err.Error())
	}
	steps = append(steps, "注意：openssh 软件包仍保留在容器内，需要时可重新启动")
	return steps, nil
}

type sshReq struct {
	Name   string `json:"name"`
	Action string `json:"action"` // install | uninstall
}

func handleSSH(w http.ResponseWriter, r *http.Request) {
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
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		reply(false, "method not allowed", nil)
		return
	}
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var req sshReq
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

	switch strings.TrimSpace(req.Action) {
	case "install", "":
		steps, pass, err := installSSH(name)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			reply(false, "安装失败: "+err.Error(), map[string]any{"steps": steps})
			return
		}
		reply(true, "SSH 已启用，端口 22 对外开放（请确认上游已放行）", map[string]any{
			"steps": steps, "password": pass, "login": "ssh root@" + firstIPv6(name),
		})
	case "uninstall":
		steps, err := uninstallSSH(name)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			reply(false, "卸载失败: "+err.Error(), map[string]any{"steps": steps})
			return
		}
		reply(true, "SSH 已停止", map[string]any{"steps": steps})
	default:
		w.WriteHeader(http.StatusBadRequest)
		reply(false, "未知操作: "+req.Action, nil)
	}
}

// firstIPv6 取容器第一个公网 IPv6（用于提示登录地址）
func firstIPv6(name string) string {
	for _, ip := range configIPv6(name) {
		if strings.Contains(ip, ":") && !strings.HasPrefix(ip, "fe80") {
			return "[" + ip + "]"
		}
	}
	return "<容器IPv6>"
}
