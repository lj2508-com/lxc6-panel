// 资源历史：环形缓冲，供前端画近 1 小时的趋势曲线
package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	histSize     = 720             // 最多保留 720 点
	histInterval = 5 * time.Second // 采样间隔（面板 5 秒轮询一次）
)

// HistPoint 一个采样点
type HistPoint struct {
	TS    int64   `json:"ts"`     // 采样时间（unix 秒）
	CPU   float64 `json:"cpu"`    // CPU 使用率 %
	Mem   float64 `json:"mem"`    // 内存使用率 %
	Disk  float64 `json:"disk"`   // 磁盘使用率 %
	RxKBs float64 `json:"rx_kbs"` // 入站速率 KB/s
	TxKBs float64 `json:"tx_kbs"` // 出站速率 KB/s
}

var (
	histMu     sync.RWMutex
	histBuf    []HistPoint
	histLastAt time.Time

	netRateMu sync.Mutex
	netPrevRx uint64
	netPrevTx uint64
	netPrevAt time.Time
)

// readNetTotals 从 <proc>/net/dev 汇总非 lo 接口的累计收发字节
func readNetTotals() (rx, tx uint64) {
	for _, line := range strings.Split(readFile(*procRoot+"/net/dev"), "\n") {
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		if strings.TrimSpace(line[:i]) == "lo" {
			continue
		}
		f := strings.Fields(line[i+1:])
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
	}
	return rx, tx
}

func round1(v float64) float64 {
	if v < 0 {
		v = 0
	}
	return float64(int64(v*10+0.5)) / 10
}

// pushSample 记录一个采样点（按 histInterval 节流，由 collectAll 调用）
func pushSample(st Stats) {
	now := time.Now()

	histMu.Lock()
	if !histLastAt.IsZero() && now.Sub(histLastAt) < histInterval {
		histMu.Unlock()
		return
	}
	histLastAt = now
	histMu.Unlock()

	// 网络速率：用两次累计值的差
	rx, tx := readNetTotals()
	var rxKBs, txKBs float64
	netRateMu.Lock()
	if !netPrevAt.IsZero() {
		if dt := now.Sub(netPrevAt).Seconds(); dt > 0.5 {
			rxKBs = float64(rx-netPrevRx) / dt / 1024
			txKBs = float64(tx-netPrevTx) / dt / 1024
		}
	}
	netPrevRx, netPrevTx, netPrevAt = rx, tx, now
	netRateMu.Unlock()

	p := HistPoint{
		TS:    now.Unix(),
		CPU:   round1(st.CPU.UsagePct),
		Mem:   round1(st.Counts.MemUsedPct),
		Disk:  round1(st.Counts.DiskUsedPct),
		RxKBs: round1(rxKBs),
		TxKBs: round1(txKBs),
	}

	histMu.Lock()
	histBuf = append(histBuf, p)
	if len(histBuf) > histSize {
		histBuf = histBuf[len(histBuf)-histSize:]
	}
	histMu.Unlock()
}

// handleHistory 返回历史曲线数据：/api/history?minutes=60
func handleHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !authOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	minutes := 60
	if v := r.URL.Query().Get("minutes"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 60 {
			minutes = n
		}
	}
	cutoff := time.Now().Add(-time.Duration(minutes) * time.Minute).Unix()

	histMu.RLock()
	pts := make([]HistPoint, 0, len(histBuf))
	for _, p := range histBuf {
		if p.TS >= cutoff {
			pts = append(pts, p)
		}
	}
	histMu.RUnlock()

	var cpuMax, memMax, diskMax, rxMax, txMax, cpuSum, memSum float64
	for _, p := range pts {
		if p.CPU > cpuMax {
			cpuMax = p.CPU
		}
		if p.Mem > memMax {
			memMax = p.Mem
		}
		if p.Disk > diskMax {
			diskMax = p.Disk
		}
		if p.RxKBs > rxMax {
			rxMax = p.RxKBs
		}
		if p.TxKBs > txMax {
			txMax = p.TxKBs
		}
		cpuSum += p.CPU
		memSum += p.Mem
	}
	summary := map[string]any{
		"cpu_max":  round1(cpuMax),
		"mem_max":  round1(memMax),
		"disk_max": round1(diskMax),
		"rx_max":   round1(rxMax),
		"tx_max":   round1(txMax),
	}
	if n := float64(len(pts)); n > 0 {
		summary["cpu_avg"] = round1(cpuSum / n)
		summary["mem_avg"] = round1(memSum / n)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"points":  pts,
		"minutes": minutes,
		"count":   len(pts),
		"summary": summary,
	})
}
