// 告警：服务掉线 / 磁盘或内存紧张 / 容器 OOM
//
// 设计：不引入常驻进程。面板每 5 秒采集一次，采集后评估一次；
// webhook 只在「告警集合发生变化」时发一次，避免刷屏。
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Alert 一条告警
type Alert struct {
	Level string `json:"level"` // warn | crit
	Code  string `json:"code"`  // 稳定标识，用于去重与变化检测
	Msg   string `json:"msg"`
}

const (
	defaultDiskPct = 90.0 // 磁盘使用率默认阈值 %
	defaultMemPct  = 90.0 // 内存使用率默认阈值 %
	oomCacheTTL    = 30 * time.Second

	// 单容器内存占其上限的百分比，超过就提前预警（而不是等 OOM kill）
	alertCtrMemPct = 85.0
)

// 取实际阈值：配置里设了就用配置，否则用默认值
func diskThreshold() float64 {
	if cfg.AlertDiskPct > 0 {
		return float64(cfg.AlertDiskPct)
	}
	return defaultDiskPct
}

func memThreshold() float64 {
	if cfg.AlertMemPct > 0 {
		return float64(cfg.AlertMemPct)
	}
	return defaultMemPct
}

var (
	alertMu      sync.Mutex
	alertLastSig string

	oomMu    sync.Mutex
	oomCache = map[string]oomInfo{}
)

type oomInfo struct {
	Count int64
	At    time.Time
}

// oomKillCount 读容器 cgroup 的 oom_kill 计数（缓存 30 秒，避免每次轮询都 fork）
func oomKillCount(name string) int64 {
	oomMu.Lock()
	if c, ok := oomCache[name]; ok && time.Since(c.At) < oomCacheTTL {
		oomMu.Unlock()
		return c.Count
	}
	oomMu.Unlock()

	var count int64
	out := runShort(3*time.Second, "lxc-cgroup", "-n", name, "memory.events")
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "oom_kill" {
			if v, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				count = v
			}
		}
	}

	oomMu.Lock()
	oomCache[name] = oomInfo{Count: count, At: time.Now()}
	oomMu.Unlock()
	return count
}

// computeAlerts 根据一次采集结果评估告警
func computeAlerts(st Stats) []Alert {
	as := []Alert{}

	for _, s := range st.Services {
		status := strings.ToLower(strings.TrimSpace(s.Status))
		if status == "" || status == "absent" {
			continue // 未安装的服务不算告警
		}
		// 每个容器的 systemd unit（lxc-<名字>）由 lxc-autostart / webmgr boot 管理，
		// 默认就是 inactive（启用它的 ExecStop=lxc-stop 会在停止 unit 时杀掉容器），
		// 所以不能当成「服务挂了」来告警。
		if strings.HasPrefix(s.Name, "lxc-") {
			continue
		}
		if status != "active" && status != "running" {
			as = append(as, Alert{
				Level: "crit",
				Code:  "svc:" + s.Name,
				Msg:   fmt.Sprintf("服务 %s 未运行（%s）", s.Name, s.Status),
			})
		}
	}

	if st.Counts.DiskUsedPct >= diskThreshold() {
		as = append(as, Alert{
			Level: "crit",
			Code:  "disk",
			Msg:   fmt.Sprintf("磁盘使用率 %.1f%%（阈值 %.0f%%），建议清理", st.Counts.DiskUsedPct, diskThreshold()),
		})
	}
	if st.Counts.MemUsedPct >= memThreshold() {
		as = append(as, Alert{
			Level: "warn",
			Code:  "mem",
			Msg:   fmt.Sprintf("内存使用率 %.1f%%（阈值 %.0f%%）", st.Counts.MemUsedPct, memThreshold()),
		})
	}

	for _, c := range st.Containers {
		if c.State != "RUNNING" {
			continue
		}
		// 内存水位：当前用量接近 cgroup 上限时提前预警，避免直接 OOM kill
		if c.MemMax > 0 {
			pct := float64(c.MemCur) / float64(c.MemMax) * 100
			if pct >= alertCtrMemPct {
				as = append(as, Alert{
					Level: "warn",
					Code:  "ctrmem:" + c.Name,
					Msg: fmt.Sprintf("容器 %s 内存已用 %.0f%%（%d / %d MB），建议调大上限或放开 swap",
						c.Name, pct, c.MemCur/1024/1024, c.MemMax/1024/1024),
				})
			}
		}
		if n := oomKillCount(c.Name); n > 0 {
			as = append(as, Alert{
				Level: "warn",
				Code:  "oom:" + c.Name,
				Msg:   fmt.Sprintf("容器 %s 发生过 %d 次 OOM kill（内存上限可能偏小）", c.Name, n),
			})
		}
	}
	return as
}

// alertSignature 告警集合的稳定指纹（与顺序无关）
func alertSignature(as []Alert) string {
	codes := make([]string, 0, len(as))
	for _, a := range as {
		codes = append(codes, a.Code)
	}
	sort.Strings(codes)
	sum := sha256.Sum256([]byte(strings.Join(codes, ",")))
	return hex.EncodeToString(sum[:8])
}

// notifyWebhook 告警集合变化时发一次 POST（异步，失败忽略）
func notifyWebhook(as []Alert) {
	url := strings.TrimSpace(cfg.AlertWebhook)
	if url == "" {
		return
	}
	sig := alertSignature(as)
	alertMu.Lock()
	if sig == alertLastSig {
		alertMu.Unlock()
		return
	}
	alertLastSig = sig
	alertMu.Unlock()

	payload := map[string]any{
		"time":   time.Now().Format(time.RFC3339),
		"host":   hostNameCached(),
		"count":  len(as),
		"alerts": as,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	go func() {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		cli := &http.Client{Timeout: 8 * time.Second}
		if resp, err := cli.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
}

var (
	hostNameOnce sync.Once
	hostNameVal  string
)

func hostNameCached() string {
	hostNameOnce.Do(func() {
		hostNameVal = strings.TrimSpace(runShort(2*time.Second, "hostname"))
	})
	return hostNameVal
}

// handleAlerts 供脚本/外部查询：/api/alerts
func handleAlerts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !authOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	st := collectAll()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     true,
		"count":  len(st.Alerts),
		"alerts": st.Alerts,
	})
}
