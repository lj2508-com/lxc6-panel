// 容器创建功能：以 Alpine minirootfs 为模板，创建纯 IPv6 的 LXC 容器
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	nameRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	templateGZ = "/var/lib/lxc/.alpine-rootfs.tar.gz" // 默认值，配置文件可覆盖
)

func tmplPath() string {
	if cfg.Template != "" {
		return cfg.Template
	}
	return templateGZ
}

type createReq struct {
	Name     string `json:"name"`
	Suffix   string `json:"suffix"`    // 例如 "11" 或 "::11"，或完整地址
	MemMB    int    `json:"mem_mb"`    // 内存上限
	SwapMB   int    `json:"swap_mb"`   // 虚拟内存（swap）上限，0 = 不给 swap
	CPUPct   int    `json:"cpu_pct"`   // CPU 限制，100 = 1 核，0 = 不限
	NetTxKbps int   `json:"net_tx_kbps"` // 上行限速 kbit/s，0 = 不限
	NetRxKbps int   `json:"net_rx_kbps"` // 下行限速 kbit/s，0 = 不限
	Nat4      bool   `json:"nat4"`        // 是否给容器一条 IPv4 通道（NAT）
	Nat4Ports string `json:"nat4_ports"`  // 端口映射，如 "8080:80,2222:22/tcp"
	DiskMB   int    `json:"disk_mb"`   // 磁盘上限
	Start    bool   `json:"start"`     // 创建后是否启动
	Autostart bool  `json:"autostart"` // 是否开机自启
	SetPassword bool `json:"set_password"` // 是否生成 root 登录密码
	SSH         bool `json:"ssh"`          // 是否安装 SSH 服务（openssh）
}

type createResp struct {
	OK      bool     `json:"ok"`
	Error   string   `json:"error,omitempty"`
	Message string   `json:"message,omitempty"`
	Name    string   `json:"name,omitempty"`
	IPv6    string   `json:"ipv6,omitempty"`
	Steps   []string `json:"steps,omitempty"`
	Password string  `json:"password,omitempty"`
}

// 计算下一个可用地址后缀
func nextFreeSuffix(containers []Container) string {
	used := map[int]bool{}
	addUsed := func(ip string) {
		// 形如 2001:db8:abcd::NN
		if i := strings.LastIndex(ip, "::"); i >= 0 {
			tail := ip[i+2:]
			if tail != "" {
				if n, err := strconv.ParseInt(tail, 16, 32); err == nil {
					used[int(n)] = true
				}
			}
		}
	}
	for _, line := range strings.Split(readFile(*ndpConf), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			addUsed(line)
		}
	}
	for _, c := range containers {
		for _, ip := range c.IPv6 {
			addUsed(ip)
		}
	}
	// 宿主自身占用的 ::1..::N 也算
	for _, ip := range collectNet().IPv6 {
		addUsed(ip)
	}
	// 从 ::10 开始找（与已用地址同一数值空间：均为十六进制解析）
	for n := 0x10; n < 0xfffe; n++ {
		if !used[n] {
			return fmt.Sprintf("%x", n)
		}
	}
	return ""
}

func prefixOf() string {
	if strings.TrimSpace(cfg.Prefix) != "" {
		return cfg.Prefix
	}
	for _, ip := range collectNet().IPv6 {
		parts := strings.Split(ip, ":")
		if len(parts) >= 3 {
			return parts[0] + ":" + parts[1] + ":" + parts[2] + "::"
		}
	}
	return ""
}

// 把用户输入的后缀/地址规范化成完整 IPv6
func normalizeAddr(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", fmt.Errorf("地址不能为空")
	}
	var full string
	switch {
	case strings.Contains(input, ":"):
		if strings.HasPrefix(input, "::") {
			full = prefixOf() + strings.TrimPrefix(input, "::")
		} else {
			full = input
		}
	default:
		full = prefixOf() + input
	}
	full = strings.TrimSuffix(full, "/128")
	ip := net.ParseIP(full)
	if ip == nil || ip.To4() != nil {
		return "", fmt.Errorf("地址格式不正确: %s", input)
	}
	if !strings.HasPrefix(full, prefixOf()) {
		return "", fmt.Errorf("地址必须属于本站前缀 %s/48", prefixOf())
	}
	return full, nil
}

func addrInUse(addr string) bool {
	for _, line := range strings.Split(readFile(*ndpConf), "\n") {
		if strings.TrimSpace(line) == addr {
			return true
		}
	}
	for _, n := range listContainerNames() {
		for _, ip := range configIPv6(n) {
			if ip == addr {
				return true
			}
		}
	}
	for _, ip := range collectNet().IPv6 {
		if ip == addr {
			return true
		}
	}
	return false
}

// 确保 Alpine 模板存在
func ensureTemplate() (string, error) {
	if st, err := os.Stat(tmplPath()); err == nil && st.Size() > 1_000_000 {
		return "", nil
	}
	// 下载 minirootfs
	out := runShort(20*time.Second, "sh", "-c",
		`base=https://dl-cdn.alpinelinux.org/alpine/latest-stable/releases/x86_64; `+
			`f=$(curl -fsSL "$base/" | grep -oE 'alpine-minirootfs-[0-9]+\.[0-9]+\.[0-9]+-x86_64\.tar\.gz' | sort -u | tail -1); `+
			`echo "$f"`)
	if out == "" || !strings.HasPrefix(out, "alpine-minirootfs") {
		return "无法获取 Alpine 模板版本列表", fmt.Errorf("template list failed")
	}
	base := "https://dl-cdn.alpinelinux.org/alpine/latest-stable/releases/x86_64"
	if msg := runShort(180*time.Second, "curl", "-fsSL", "-o", tmplPath(), base+"/"+out); msg != "" {
		// curl 失败时通常无输出，检查文件
		_ = msg
	}
	if st, err := os.Stat(tmplPath()); err != nil || st.Size() < 1_000_000 {
		return "下载 Alpine 模板失败", fmt.Errorf("template download failed")
	}
	return "", nil
}

func handleCreate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"ok":false,"error":"method not allowed"}`))
		return
	}
	if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error":"content-type must be application/json"}`))
		return
	}
	var req createReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error":"bad json"}`))
		return
	}

	steps := []string{}
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(createResp{OK: false, Error: msg, Steps: steps})
	}

	// 参数校验
	req.Name = strings.TrimSpace(strings.ToLower(req.Name))
	if !nameRe.MatchString(req.Name) {
		fail(400, "名称需为 2-31 位小写字母/数字/连字符，且以字母开头")
		return
	}
	if req.MemMB <= 0 {
		req.MemMB = 128
	}
	if req.MemMB < 32 || req.MemMB > 1024 {
		fail(400, "内存需在 32-1024 MB 之间")
		return
	}
	// 虚拟内存（swap）：0 = 不给；上限取内存上限的 2 倍，且不超过 2048 MB
	if req.SwapMB < 0 {
		req.SwapMB = 0
	}
	if req.SwapMB > 0 {
		swapCap := req.MemMB * 2
		if swapCap > 2048 {
			swapCap = 2048
		}
		if req.SwapMB > swapCap {
			fail(400, fmt.Sprintf("虚拟内存不能超过内存上限的 2 倍（最多 %d MB）", swapCap))
			return
		}
	}
	// CPU：0 = 不限；否则 10-400（100 = 1 核）
	if req.CPUPct < 0 {
		req.CPUPct = 0
	}
	if req.CPUPct != 0 && (req.CPUPct < 10 || req.CPUPct > 400) {
		fail(400, "CPU 限制需为 0（不限）或 10-400（100 = 1 核）")
		return
	}
	// 带宽：0 = 不限；否则 64-1000000 kbit/s
	for _, v := range []struct {
		val  int
		name string
	}{{req.NetTxKbps, "上行带宽"}, {req.NetRxKbps, "下行带宽"}} {
		if v.val < 0 {
			fail(400, v.name+"不能为负")
			return
		}
		if v.val != 0 && (v.val < 64 || v.val > 1000000) {
			fail(400, v.name+"需为 0（不限）或 64-1000000 kbit/s")
			return
		}
	}
	if (req.NetTxKbps > 0 || req.NetRxKbps > 0) && !netLimitAvailable() {
		fail(400, "系统缺少 tc 命令，无法做带宽限制（apt install iproute2）")
		return
	}
	// NAT4：可选，给了端口映射就说明想要 IPv4 入口，自动开
	req.Nat4Ports = strings.TrimSpace(req.Nat4Ports)
	if req.Nat4Ports != "" {
		req.Nat4 = true
	}
	var nat4PortList []nat4Port
	if req.Nat4 {
		if !nat4Available() {
			fail(400, "系统缺少 iptables，无法启用 NAT4")
			return
		}
		pl, err := parseNat4Ports(req.Nat4Ports)
		if err != nil {
			fail(400, "端口映射有误: "+err.Error())
			return
		}
		nat4PortList = pl
		_ = nat4PortList
	}
	if req.DiskMB <= 0 {
		req.DiskMB = 500
	}
	if req.DiskMB < 128 || req.DiskMB > 4096 {
		fail(400, "磁盘需在 128-4096 MB 之间")
		return
	}
	// 磁盘余量检查
	if total, free, err := statfs("/var/lib/lxc"); err == nil {
		_ = total
		if free < uint64(req.DiskMB)*1024*1024/4 {
			fail(400, fmt.Sprintf("磁盘余量不足（可用 %.1f GB）", float64(free)/1024/1024/1024))
			return
		}
	}
	if _, err := os.Stat(filepath.Join(*lxcDir, req.Name)); err == nil {
		fail(409, "容器已存在: "+req.Name)
		return
	}
	addr, err := normalizeAddr(req.Suffix)
	if err != nil {
		fail(400, err.Error())
		return
	}
	if addrInUse(addr) {
		fail(409, "地址已被占用: "+addr)
		return
	}

	// 串行创建，避免并发打架
	actionMu.Lock()
	if t, ok := lastAction["__create__"]; ok && time.Since(t) < 5*time.Second {
		actionMu.Unlock()
		fail(429, "创建过于频繁，请稍候")
		return
	}
	lastAction["__create__"] = time.Now()
	actionMu.Unlock()

	dir := filepath.Join(*lxcDir, req.Name)
	rootfs := filepath.Join(dir, "rootfs")
	raw := filepath.Join(dir, "rootfs.raw")

	// 1) 模板
	steps = append(steps, "检查 Alpine 模板")
	if msg, err := ensureTemplate(); err != nil {
		fail(500, msg)
		return
	}

	// 2) 目录与镜像
	steps = append(steps, "创建 500MB 磁盘镜像")
	if err := os.MkdirAll(rootfs, 0755); err != nil {
		fail(500, "创建目录失败: "+err.Error())
		return
	}
	if out := runShort(20*time.Second, "truncate", "-s", fmt.Sprintf("%dM", req.DiskMB), raw); out != "" {
		// truncate 正常无输出
	}
	if _, err := os.Stat(raw); err != nil {
		fail(500, "创建镜像文件失败")
		return
	}
	if out := runShort(30*time.Second, "mkfs.ext4", "-q", "-F", raw); out != "" {
		_ = out
	}

	// 3) 挂载并解压模板
	steps = append(steps, "挂载镜像")
	if out := runShort(20*time.Second, "mount", "-o", "loop", raw, rootfs); out != "" && !isMountpoint(rootfs) {
		fail(500, "挂载失败: "+out)
		return
	}
	steps = append(steps, "解压 Alpine 系统")
	if out := runShort(60*time.Second, "tar", "-xzf", tmplPath(), "-C", rootfs); out != "" {
		// tar 成功无输出
	}
	if _, err := os.Stat(filepath.Join(rootfs, "sbin", "init")); err != nil {
		runShort(10*time.Second, "umount", rootfs)
		fail(500, "模板解压后缺少 /sbin/init，创建中止")
		return
	}

	// 4) 基础配置
	steps = append(steps, "写入基础配置")
	_ = os.WriteFile(filepath.Join(rootfs, "etc/hostname"), []byte(req.Name+"\n"), 0644)
	_ = os.WriteFile(filepath.Join(rootfs, "etc/hosts"),
		[]byte("127.0.0.1 localhost\n::1 localhost\n"+addr+" "+req.Name+"\n"), 0644)
	_ = os.WriteFile(filepath.Join(rootfs, "etc/network/interfaces"),
		[]byte("auto lo\niface lo inet loopback\n\nauto eth0\niface eth0 inet manual\n"), 0644)
	// DNS：IPv6 优先，同时给出 IPv4 兜底。
	// 在「逐地址 NDP」型服务商上若没启用插件，容器 IPv6 出不去，
	// 此时只有 IPv6 DNS 会让容器内所有域名解析直接失败（连 apk 都装不了）。
	_ = os.WriteFile(filepath.Join(rootfs, "etc/resolv.conf"),
		[]byte("nameserver 2606:4700:4700::1111\nnameserver 2001:4860:4860::8888\n"+
			"nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0644)

	// 4.5) 设置 root 密码（此时 rootfs 已挂载，直接 chroot 写入）
	var newPass string
	if req.SetPassword {
		steps = append(steps, "设置 root 登录密码")
		newPass = genPassword()
		if msg, err := chrootSetPassword(rootfs, newPass); err != nil {
			steps = append(steps, "设置密码失败: "+msg)
			newPass = ""
		}
	}

	// 5) 卸载（随后由 LXC 自行挂载）
	steps = append(steps, "卸载镜像")
	runShort(15*time.Second, "umount", rootfs)

	// 5.5) 保存密码到容器元数据
	if newPass != "" {
		if err := saveContainerPassword(req.Name, newPass); err != nil {
			steps = append(steps, "密码保存失败: "+err.Error())
		} else {
			steps = append(steps, "密码已记录到 webmgr.meta")
		}
	}

	// 6) 写 LXC 配置
	steps = append(steps, "生成 LXC 配置")
	autostart := 0
	if req.Autostart {
		autostart = 1
	}

	// 虚拟内存与 CPU 限额（写入 cgroup2）
	swapBytes := req.SwapMB * 1024 * 1024
	cpuMax := "max 100000"
	if req.CPUPct > 0 {
		cpuMax = fmt.Sprintf("%d 100000", req.CPUPct*1000)
	}
	// NAT4：分配私有 IPv4 并写进网络配置
	nat4Addr := ""
	netExtra := ""
	if req.Nat4 {
		a, err := nat4AllocAddr(req.Name)
		if err != nil {
			fail(409, err.Error())
			return
		}
		nat4Addr = a
		netExtra = fmt.Sprintf("lxc.net.0.ipv4.address = %s/24\nlxc.net.0.ipv4.gateway = %s\n", a, nat4Gateway)
	}
	cfgTxt := strings.NewReplacer(
		"BRIDGE_NAME", cfg.Bridge,
		"GW_ADDR", cfg.ContainerGW,
	).Replace(fmt.Sprintf(`lxc.include = /usr/share/lxc/config/common.conf
lxc.arch = amd64
lxc.uts.name = %s
lxc.rootfs.path = loop:%s
lxc.mount.auto = proc:mixed sys:ro cgroup:mixed
lxc.apparmor.profile = unconfined
lxc.net.0.type = veth
lxc.net.0.link = BRIDGE_NAME
lxc.net.0.flags = up
lxc.net.0.ipv6.address = %s/128
lxc.net.0.ipv6.gateway = GW_ADDR
%slxc.cgroup2.memory.max = %d
lxc.cgroup2.memory.swap.max = %d
lxc.cgroup2.cpu.max = %s
lxc.cgroup2.pids.max = 512
lxc.start.auto = %d
`, req.Name, raw, addr, netExtra, req.MemMB*1024*1024, swapBytes, cpuMax, autostart))
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfgTxt), 0644); err != nil {
		fail(500, "写配置失败: "+err.Error())
		return
	}

	// 6.5) NAT4 元数据先落盘（容器未启动时也要记住，启动流程会按它挂规则）
	if req.Nat4 {
		_ = metaSet(req.Name, nat4MetaKey, "1")
		_ = metaSet(req.Name, nat4PortsKey, req.Nat4Ports)
	}

	// 7) 交给网络插件注册地址（未配置插件时跳过）
	pluginMsg := ""
	if pluginConfigured() && cfg.PluginEnable {
		steps = append(steps, "网络插件注册地址")
		res := pluginRegister(req.Name, addr)
		if !res.OK {
			pluginMsg = warnIfPluginFailed(res)
		}
	}

	// 8) 可选启动
	if req.Start {
		steps = append(steps, "启动容器")
		out := runShort(30*time.Second, "lxc-start", "-n", req.Name, "-d")
		time.Sleep(2500 * time.Millisecond)
		if st := runShort(3*time.Second, "lxc-info", "-n", req.Name, "-sH"); st != "RUNNING" {
			fail(500, "容器创建成功但启动失败: "+out)
			return
		}

		// NAT4：IPv4 出口 + 端口映射
		if req.Nat4 {
			steps = append(steps, "配置 NAT4（IPv4 通道）")
			if msg, err := applyNat4(req.Name, true); err != nil {
				steps = append(steps, "NAT4 失败: "+err.Error())
			} else {
				steps = append(steps, msg)
			}
		}

		// 带宽限制（tc 挂在宿主侧 veth 上）
		if req.NetTxKbps > 0 || req.NetRxKbps > 0 {
			steps = append(steps, "应用带宽限制")
			if msg, err := applyNetLimit(req.Name, req.NetTxKbps, req.NetRxKbps); err != nil {
				steps = append(steps, "带宽限制失败: "+err.Error())
			} else {
				steps = append(steps, msg)
				if e := saveNetLimit(req.Name, req.NetTxKbps, req.NetRxKbps); e != nil {
					steps = append(steps, "带宽设置未持久化: "+e.Error())
				}
			}
		}
	}

	// 8.2) 安装 procps：让容器里的 free/top 显示容器视角的内存，而不是宿主的
	// （Alpine 自带的 free 来自 busybox，用 sysinfo() 读宿主内存，会绕过 lxcfs）
	procMsg := ""
	if req.Start {
		steps = append(steps, "安装 procps（容器视角的 free/top）")
		if out, e := attach(req.Name, 180*time.Second, "apk add --no-cache procps 2>&1 | tail -2"); e != nil {
			steps = append(steps, "procps 安装失败（不影响使用）: "+firstLine(out))
			procMsg = "procps 未安装（free 会显示宿主内存）"
		} else {
			steps = append(steps, "procps 已安装")
		}
	}

	// 8.5) 可选安装 SSH（需要容器运行中）
	sshMsg := ""
	if req.SSH {
		if !req.Start {
			steps = append(steps, "跳过 SSH 安装（容器未启动）")
			sshMsg = "SSH 未安装：容器未启动，可稍后在面板里安装"
		} else {
			steps = append(steps, "安装 SSH 服务（openssh）")
			stSteps, spass, serr := installSSH(req.Name)
			steps = append(steps, stSteps...)
			if serr != nil {
				sshMsg = "SSH 安装失败: " + serr.Error()
			} else {
				sshMsg = "SSH 已启用（端口 22）"
				if newPass == "" && spass != "" {
					newPass = spass
				}
			}
		}
	}

	// 清缓存（延迟二次清理，避免后台刷新把旧数据写回）
	invalidateCache()

	msg := fmt.Sprintf("容器 %s 创建成功，地址 %s，内存 %d MB，磁盘 %d MB", req.Name, addr, req.MemMB, req.DiskMB)
	if req.SwapMB > 0 {
		msg += fmt.Sprintf("，虚拟内存 %d MB", req.SwapMB)
	}
	if req.CPUPct > 0 {
		msg += fmt.Sprintf("，CPU %d%%", req.CPUPct)
	}
	if req.NetTxKbps > 0 || req.NetRxKbps > 0 {
		msg += fmt.Sprintf("，带宽 上行 %d / 下行 %d kbit/s", req.NetTxKbps, req.NetRxKbps)
	}
	if req.Nat4 && nat4Addr != "" {
		if req.Nat4Ports != "" {
			msg += fmt.Sprintf("，NAT4 地址 %s（端口映射 %s）", nat4Addr, req.Nat4Ports)
		} else {
			msg += fmt.Sprintf("，NAT4 地址 %s（仅出口）", nat4Addr)
		}
	}
	if req.Start {
		msg += "，已启动"
	}
	if pluginMsg != "" {
		msg += "；" + pluginMsg
	}
	if sshMsg != "" {
		msg += "；" + sshMsg
	}
	if procMsg != "" {
		msg += "；" + procMsg
	}
	if newPass != "" {
		msg += "；root 密码 " + newPass
	}
	_ = json.NewEncoder(w).Encode(createResp{
		OK: true, Message: msg, Name: req.Name, IPv6: addr, Steps: steps, Password: newPass,
	})
}

func openAppend(path string) *os.File {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil
	}
	return f
}

// 供 /api/addresses 使用：给出下一个可用后缀
func nextFreeSuffixForView() string {
	return nextFreeSuffix(collectContainers())
}

var _ = math.Round

// firstLine 取输出的第一行，用于步骤日志里简短提示
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}