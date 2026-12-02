// 容器带宽限制：用 tc 在宿主侧 veth 上做限速
//
// 方向说明（以容器视角命名）：
//   上行（容器 → 外网）= 报文进入宿主 veth 的 ingress → 用 ingress qdisc + police
//   下行（外网 → 容器）= 报文从宿主 veth 发出（egress）→ 用 root tbf
//
// 限制值是 kbit/s，0 表示不限。配置持久化在容器的 webmgr.meta 里
// （net_tx_kbps / net_rx_kbps），容器启动后由 webmgr 重新挂上。
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var metaMu sync.Mutex

// metaGet 读 webmgr.meta 里某个 key 的值
func metaGet(name, key string) string {
	for _, line := range strings.Split(readFile(passMetaPath(name)), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key+"=") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+"="))
		}
	}
	return ""
}

// metaSet 写 webmgr.meta 里的 key；val 为空串表示删除该行
func metaSet(name, key, val string) error {
	metaMu.Lock()
	defer metaMu.Unlock()

	p := passMetaPath(name)
	kept := []string{}
	for _, line := range strings.Split(readFile(p), "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, key+"=") {
			continue
		}
		kept = append(kept, t)
	}
	if strings.TrimSpace(val) != "" {
		kept = append(kept, key+"="+strings.TrimSpace(val))
	}
	if len(kept) == 0 {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return os.WriteFile(p, []byte(strings.Join(kept, "\n")+"\n"), 0600)
}

// netLimitOf 读取容器已保存的带宽限制（kbit/s）
func netLimitOf(name string) (txKbps, rxKbps int) {
	if v := metaGet(name, "net_tx_kbps"); v != "" {
		txKbps, _ = strconv.Atoi(v)
	}
	if v := metaGet(name, "net_rx_kbps"); v != "" {
		rxKbps, _ = strconv.Atoi(v)
	}
	if txKbps < 0 {
		txKbps = 0
	}
	if rxKbps < 0 {
		rxKbps = 0
	}
	return txKbps, rxKbps
}

// saveNetLimit 保存带宽限制到 meta（0 表示不限，会清除对应项）
func saveNetLimit(name string, txKbps, rxKbps int) error {
	if err := metaSet(name, "net_tx_kbps", strconv.Itoa(txKbps)); err != nil {
		return err
	}
	return metaSet(name, "net_rx_kbps", strconv.Itoa(rxKbps))
}

// hostVeth 找出容器 eth0 在宿主侧对应的 veth 名字
//
// 做法：容器内 /sys/class/net/eth0/iflink 给出对端（宿主侧 veth）的 ifindex，
// 再在宿主上按 ifindex 反查网卡名。
func hostVeth(name string) string {
	iflink := strings.TrimSpace(runShort(4*time.Second, "lxc-attach", "-n", name, "--", "cat", "/sys/class/net/eth0/iflink"))
	if iflink == "" {
		return ""
	}
	for _, line := range strings.Split(runShort(4*time.Second, "ip", "-o", "link", "show"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		idx := strings.TrimSuffix(f[0], ":")
		if idx != iflink {
			continue
		}
		n := strings.TrimSuffix(f[1], ":")
		if i := strings.IndexByte(n, '@'); i > 0 { // vethXXX@if9
			n = n[:i]
		}
		return n
	}
	return ""
}

// burstFor 按速率算一个合适的 burst（字节）。太小会压不满带宽，太大会放过短时尖峰。
func burstFor(rateKbps int) string {
	b := rateKbps * 6 // ≈ 0.05s 的流量（kb → 字节再取 5%）
	if b < 32*1024 {
		b = 32 * 1024
	}
	if b > 4*1024*1024 {
		b = 4 * 1024 * 1024
	}
	return strconv.Itoa(b)
}

// clearNetLimit 摘掉 veth 上的限速规则（不存在时静默）
func clearNetLimit(veth string) {
	if veth == "" {
		return
	}
	runShort(5*time.Second, "tc", "qdisc", "del", "dev", veth, "root")
	runShort(5*time.Second, "tc", "qdisc", "del", "dev", veth, "ingress")
}

// applyNetLimit 给容器挂带宽限制；两个值都为 0 时表示清除限制
//
// 返回给用户看的说明文字。只有明确失败时才返回 error（例如找不到 veth 或没装 tc）。
func applyNetLimit(name string, txKbps, rxKbps int) (string, error) {
	// 找一个已经存在的 veth：容器刚启动时可能还没就绪，重试几次
	var veth string
	for i := 0; i < 8; i++ {
		if veth = hostVeth(name); veth != "" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if veth == "" {
		if txKbps == 0 && rxKbps == 0 {
			return "", nil // 本来就不需要限制，找不到也无所谓
		}
		return "", fmt.Errorf("找不到容器的 veth 网卡（容器可能未运行）")
	}

	// 先清干净，再按需重挂，保证幂等
	clearNetLimit(veth)
	if txKbps == 0 && rxKbps == 0 {
		return "已取消带宽限制", nil
	}
	if out := runShort(3*time.Second, "sh", "-c", "command -v tc"); out == "" {
		return "", fmt.Errorf("系统缺少 tc 命令（apt install iproute2）")
	}

	msgs := []string{}
	if rxKbps > 0 {
		// 下行：宿主 → 容器，走 veth 的 egress
		cmd := fmt.Sprintf("tc qdisc replace dev %s root tbf rate %dkbit burst %s latency 50ms",
			veth, rxKbps, burstFor(rxKbps))
		if out, err := runShortErr(10*time.Second, "sh", "-c", cmd); err != nil {
			return "", fmt.Errorf("下行限速失败: %s %s", err.Error(), firstLine(out))
		}
		msgs = append(msgs, fmt.Sprintf("下行 %d kbit/s", rxKbps))
	}
	if txKbps > 0 {
		// 上行：容器 → 宿主，走 veth 的 ingress，用 police 丢包
		if _, err := runShortErr(10*time.Second, "sh", "-c",
			"tc qdisc replace dev "+veth+" handle ffff: ingress"); err != nil {
			return "", fmt.Errorf("上行限速初始化失败")
		}
		cmd := fmt.Sprintf("tc filter replace dev %s parent ffff: protocol all u32 match u32 0 0 police rate %dkbit burst %s drop",
			veth, txKbps, burstFor(txKbps))
		if out, err := runShortErr(10*time.Second, "sh", "-c", cmd); err != nil {
			return "", fmt.Errorf("上行限速失败: %s %s", err.Error(), firstLine(out))
		}
		msgs = append(msgs, fmt.Sprintf("上行 %d kbit/s", txKbps))
	}
	return "已限速 " + strings.Join(msgs, "，") + "（网卡 " + veth + "）", nil
}

// reapplyNetLimit 按 meta 里保存的限速重新挂上（容器启动后调用）
func reapplyNetLimit(name string) {
	tx, rx := netLimitOf(name)
	if tx == 0 && rx == 0 {
		return
	}
	_, _ = applyNetLimit(name, tx, rx)
}

// netLimitAvailable 面板用：告诉前端宿主是否有 tc
func netLimitAvailable() bool {
	return strings.TrimSpace(runShort(3*time.Second, "sh", "-c", "command -v tc")) != ""
}
