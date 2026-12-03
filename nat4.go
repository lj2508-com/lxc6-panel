// NAT4：给纯 IPv6 容器加一条 IPv4 通道
//
// 组成：
//   1. 私有网段 10.99.0.0/24（网桥 lxcbr6 上加 10.99.0.1/24 做网关）
//   2. 出口：iptables MASQUERADE（容器 → 外网）
//   3. 入口：每个容器一条独立 nat 链，按需 DNAT（宿主端口 → 容器端口）
//
// 为什么不做成默认：容器本来是纯 IPv6，多余的 IPv4 会扩大攻击面，所以按需开关。
// 规则在容器启动时由启动流程重挂（iptables 规则重启会丢）。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	nat4Subnet  = "10.99.0.0/24"
	nat4Prefix  = "10.99.0."
	nat4Gateway = "10.99.0.1"
	nat4GWAddr  = "10.99.0.1/24"

	nat4MetaKey  = "nat4"       // meta: nat4=1 表示启用
	nat4PortsKey = "nat4_ports" // meta: "8080:80,2222:22/tcp"
)

var nat4Mu sync.Mutex

// nat4Available 宿主有没有 iptables
func nat4Available() bool {
	return strings.TrimSpace(runShort(3*time.Second, "sh", "-c", "command -v iptables")) != ""
}

// nat4Chain 每个容器一条链，名字用哈希避免超过 iptables 的 28 字符上限
func nat4Chain(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "WM4" + hex.EncodeToString(sum[:4])
}

// ensureIptRule 幂等添加规则：先 -C 查，不存在才 -A
func ensureIptRule(table, chain string, spec ...string) {
	chk := append([]string{"-t", table, "-C", chain}, spec...)
	if _, err := runShortErr(5*time.Second, "iptables", chk...); err == nil {
		return
	}
	add := append([]string{"-t", table, "-A", chain}, spec...)
	runShort(5*time.Second, "iptables", add...)
}

// nat4HostReady 准备宿主侧：网桥 IPv4、转发、MASQUERADE、FORWARD（全部幂等）
func nat4HostReady() error {
	if !nat4Available() {
		return fmt.Errorf("系统缺少 iptables（apt install iptables）")
	}
	// 网桥加 IPv4 网关地址（已存在时 ip 会报 "File exists"，忽略）
	runShort(5*time.Second, "ip", "addr", "add", nat4GWAddr, "dev", cfg.Bridge)
	// 转发（可能已是 1，幂等）
	runShort(3*time.Second, "sysctl", "-w", "net.ipv4.ip_forward=1")
	// 出口 NAT
	ensureIptRule("nat", "POSTROUTING", "-s", nat4Subnet, "!", "-d", nat4Subnet, "-j", "MASQUERADE")
	// 容器 → 外网
	ensureIptRule("filter", "FORWARD", "-i", cfg.Bridge, "-j", "ACCEPT")
	// 外网 → 容器（DNAT 后目标落在私有网段，这里只放行去往该网段的转发）
	ensureIptRule("filter", "FORWARD", "-o", cfg.Bridge, "-d", nat4Subnet, "-j", "ACCEPT")
	return nil
}

// nat4IPv4Of 从容器配置里读它分到的 IPv4（没有则空）
func nat4IPv4Of(name string) string {
	for _, line := range strings.Split(readFile(*lxcDir+"/"+name+"/config"), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "lxc.net.0.ipv4.address") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		v := strings.TrimSpace(kv[1])
		if i := strings.IndexByte(v, '/'); i > 0 {
			v = v[:i]
		}
		return v
	}
	return ""
}

// nat4AllocAddr 从池里挑一个没被占用的地址
func nat4AllocAddr(name string) (string, error) {
	used := map[int]bool{}
	for _, n := range listContainerNames() {
		if n == name {
			continue
		}
		ip := nat4IPv4Of(n)
		if ip == "" {
			continue
		}
		parts := strings.Split(ip, ".")
		if len(parts) != 4 {
			continue
		}
		if v, err := strconv.Atoi(parts[3]); err == nil {
			used[v] = true
		}
	}
	for i := 2; i <= 254; i++ {
		if !used[i] {
			return nat4Prefix + strconv.Itoa(i), nil
		}
	}
	return "", fmt.Errorf("NAT4 地址池已满（10.99.0.2 - 10.99.0.254）")
}

// nat4Port 一条端口映射
type nat4Port struct {
	HostPort int
	CtrPort  int
	Proto    string // tcp | udp | both
}

// parseNat4Ports 解析 "8080:80, 2222:22/tcp" 这类写法
func parseNat4Ports(s string) ([]nat4Port, error) {
	out := []nat4Port{}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, nil
	}
	seen := map[string]bool{}
	for _, item := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';' || r == '\n' || r == '\t'
	}) {
		if item == "" {
			continue
		}
		proto := "both"
		if i := strings.LastIndexByte(item, '/'); i > 0 {
			p := strings.ToLower(item[i+1:])
			if p != "tcp" && p != "udp" {
				return nil, fmt.Errorf("协议只能是 tcp 或 udp：%s", item)
			}
			proto = p
			item = item[:i]
		}
		kv := strings.SplitN(item, ":", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("端口映射格式应为 宿主端口:容器端口，例如 8080:80")
		}
		hp, err1 := strconv.Atoi(strings.TrimSpace(kv[0]))
		cp, err2 := strconv.Atoi(strings.TrimSpace(kv[1]))
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("端口必须是数字：%s", item)
		}
		if hp < 1 || hp > 65535 || cp < 1 || cp > 65535 {
			return nil, fmt.Errorf("端口需在 1-65535：%s", item)
		}
		key := fmt.Sprintf("%d/%s", hp, proto)
		if seen[key] {
			return nil, fmt.Errorf("宿主端口重复：%d/%s", hp, proto)
		}
		seen[key] = true
		out = append(out, nat4Port{HostPort: hp, CtrPort: cp, Proto: proto})
	}
	// 排序让规则顺序稳定
	sort.Slice(out, func(i, j int) bool {
		if out[i].HostPort != out[j].HostPort {
			return out[i].HostPort < out[j].HostPort
		}
		return out[i].Proto < out[j].Proto
	})
	return out, nil
}

// nat4PortsOf 读某容器已保存的映射
func nat4PortsOf(name string) string {
	return metaGet(name, nat4PortsKey)
}

// nat4Enabled 容器是否启用了 NAT4（含 meta 或配置里已有 IPv4 地址）
func nat4Enabled(name string) bool {
	if metaGet(name, nat4MetaKey) == "1" {
		return true
	}
	return nat4IPv4Of(name) != ""
}

// nat4ClearRules 摘掉某容器的 DNAT 链与跳转
func nat4ClearRules(name string) {
	chain := nat4Chain(name)
	// 从 PREROUTING 上摘跳转（可能不存在）
	for i := 0; i < 3; i++ {
		if _, err := runShortErr(5*time.Second, "iptables", "-t", "nat", "-D", "PREROUTING", "-j", chain); err != nil {
			break
		}
	}
	runShort(5*time.Second, "iptables", "-t", "nat", "-F", chain)
	runShort(5*time.Second, "iptables", "-t", "nat", "-X", chain)
}

// applyNat4 按容器当前状态挂/摘 NAT4 规则
//
// enabled=false 或容器没有 IPv4 → 只清理。
// 返回给用户看的说明。
func applyNat4(name string, enabled bool) (string, error) {
	nat4Mu.Lock()
	defer nat4Mu.Unlock()

	ip := nat4IPv4Of(name)
	if !enabled || ip == "" {
		nat4ClearRules(name)
		if !enabled {
			return "已关闭 NAT4", nil
		}
		return "容器没有 IPv4 地址，跳过 NAT4（需要重启容器生效）", nil
	}
	if err := nat4HostReady(); err != nil {
		return "", err
	}

	ports, err := parseNat4Ports(nat4PortsOf(name))
	if err != nil {
		return "", err
	}

	chain := nat4Chain(name)
	// 建链；已存在则清空重来，保证幂等
	if _, e := runShortErr(5*time.Second, "iptables", "-t", "nat", "-N", chain); e != nil {
		runShort(5*time.Second, "iptables", "-t", "nat", "-F", chain)
	}

	for _, p := range ports {
		protos := []string{"tcp", "udp"}
		if p.Proto != "both" {
			protos = []string{p.Proto}
		}
		for _, proto := range protos {
			runShort(5*time.Second, "iptables", "-t", "nat", "-A", chain,
				"-p", proto, "--dport", strconv.Itoa(p.HostPort),
				"-j", "DNAT", "--to-destination", ip+":"+strconv.Itoa(p.CtrPort))
		}
	}
	// 有端口才挂到 PREROUTING，避免空链白占一跳
	if len(ports) > 0 {
		ensureIptRule("nat", "PREROUTING", "-j", chain)
	}

	if len(ports) == 0 {
		return fmt.Sprintf("NAT4 就绪：容器地址 %s 可出网（未配置端口映射）", ip), nil
	}
	return fmt.Sprintf("NAT4 就绪：容器地址 %s，已映射 %d 条端口规则", ip, len(ports)), nil
}

// reapplyNat4 容器启动后按 meta 重挂（iptables 规则重启会丢）
func reapplyNat4(name string) {
	if !nat4Enabled(name) {
		return
	}
	_, _ = applyNat4(name, true)
}

// nat4Cleanup 删除容器时清理规则
func nat4Cleanup(name string) {
	nat4ClearRules(name)
}

// nat4UsedAddrs 面板用：列出已分配的 IPv4
func nat4UsedAddrs() map[string]string {
	out := map[string]string{}
	for _, n := range listContainerNames() {
		if ip := nat4IPv4Of(n); ip != "" {
			out[ip] = n
		}
	}
	return out
}
