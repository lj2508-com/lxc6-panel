// 容器导出/备份：把容器目录（配置 + 稀疏镜像 + 元数据）打成 tar.gz，可下载留档
//
// 为什么必须停止容器：运行中直接拷 rootfs.raw 可能拿到不一致的文件系统。
// 这里选择「要求停机」而不是「冒险热拷」——宁可多一步，不要给出一个坏备份。
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// 导出目录与文件名规则
const exportDir = "/var/lib/webmgr/exports"

// 自动轮转策略：保留最近 N 份，且总占用不超过上限
const (
	exportKeepCount = 3
	exportMaxBytes  = 5 << 30 // 5 GB
)

var exportNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}-\d{8}-\d{6}\.tar\.gz$`)

type exportReq struct {
	Name   string `json:"name"`
	Action string `json:"action"` // export | delete
	File   string `json:"file"`
}

// exportInfo 一个备份文件的信息
type exportInfo struct {
	File  string `json:"file"`
	Size  int64  `json:"size"`
	Bytes string `json:"size_human"`
	At    int64  `json:"at"`
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// listExports 列出备份文件（按时间倒序）
func listExports() []exportInfo {
	out := []exportInfo{}
	ents, err := os.ReadDir(exportDir)
	if err != nil {
		return out
	}
	for _, e := range ents {
		if e.IsDir() || !exportNameRe.MatchString(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, exportInfo{
			File: e.Name(), Size: fi.Size(), Bytes: humanSize(fi.Size()), At: fi.ModTime().Unix(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out
}

// handleExport 处理导出 / 删除备份 / 列出备份
//
//	POST /api/container/export   {name, action:"export"}
//	POST /api/container/export   {action:"delete", file:"..."}
//	GET  /api/container/export               → 列出备份
//	GET  /api/container/export?file=xxx.tar.gz → 下载
func handleExport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	reply := func(code int, m map[string]any) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if code != 200 {
			w.WriteHeader(code)
		}
		_ = json.NewEncoder(w).Encode(m)
	}

	if !authOK(r) {
		reply(http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	if err := os.MkdirAll(exportDir, 0750); err != nil {
		reply(http.StatusInternalServerError, map[string]any{"ok": false, "error": "创建备份目录失败: " + err.Error()})
		return
	}

	// GET：列出或下载
	if r.Method == http.MethodGet {
		if f := strings.TrimSpace(r.URL.Query().Get("file")); f != "" {
			if !exportNameRe.MatchString(f) {
				reply(http.StatusBadRequest, map[string]any{"ok": false, "error": "文件名不合法"})
				return
			}
			p := filepath.Join(exportDir, f)
			if _, err := os.Stat(p); err != nil {
				reply(http.StatusNotFound, map[string]any{"ok": false, "error": "备份不存在"})
				return
			}
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Disposition", `attachment; filename="`+f+`"`)
			http.ServeFile(w, r, p)
			return
		}
		list := listExports()
		var used int64
		for _, x := range list {
			used += x.Size
		}
		reply(200, map[string]any{
			"ok": true, "exports": list, "dir": exportDir,
			"total_size": used, "total_human": humanSize(used),
			"keep_count": exportKeepCount, "max_bytes": exportMaxBytes, "max_human": humanSize(exportMaxBytes),
		})
		return
	}

	if r.Method != http.MethodPost {
		reply(http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}

	body := make([]byte, 0, 512)
	buf := make([]byte, 512)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			body = append(body, buf[:n]...)
		}
		if err != nil {
			break
		}
		if len(body) > 4096 {
			break
		}
	}
	var req exportReq
	if err := json.Unmarshal(body, &req); err != nil {
		reply(http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}

	switch strings.TrimSpace(req.Action) {
	case "delete":
		f := strings.TrimSpace(req.File)
		if !exportNameRe.MatchString(f) {
			reply(http.StatusBadRequest, map[string]any{"ok": false, "error": "文件名不合法"})
			return
		}
		if err := os.Remove(filepath.Join(exportDir, f)); err != nil {
			reply(http.StatusInternalServerError, map[string]any{"ok": false, "error": "删除失败: " + err.Error()})
			return
		}
		reply(200, map[string]any{"ok": true, "message": "已删除备份 " + f})

	default: // export
		name := strings.TrimSpace(req.Name)
		if !validName(name) {
			reply(http.StatusBadRequest, map[string]any{"ok": false, "error": "容器名不合法"})
			return
		}
		ctDir := filepath.Join(*lxcDir, name)
		if _, err := os.Stat(filepath.Join(ctDir, "config")); err != nil {
			reply(http.StatusNotFound, map[string]any{"ok": false, "error": "容器不存在: " + name})
			return
		}
		// 运行中也能备份：先冻结文件系统活动，拷完再解冻。
		// 冻结期间进程不响应请求，但 TCP 连接不会被重置，解冻后继续跑。
		running := runShort(3*time.Second, "lxc-info", "-n", name, "-sH") == "RUNNING"
		frozen := false
		if running {
			if out, err := runShortErr(10*time.Second, "lxc-freeze", "-n", name); err != nil {
				reply(http.StatusInternalServerError, map[string]any{
					"ok":    false,
					"error": "冻结容器失败: " + err.Error() + " " + firstLine(out),
				})
				return
			}
			frozen = true
		}
		// 无论后续成功失败，都要解冻
		defer func() {
			if frozen {
				runShort(10*time.Second, "lxc-unfreeze", "-n", name)
			}
		}()

		file := fmt.Sprintf("%s-%s.tar.gz", name, time.Now().Format("20060102-150405"))
		dst := filepath.Join(exportDir, file)
		// --sparse 保留稀疏特性，避免把 700MB 名义大小全写出来
		out, err := runShortErr(600*time.Second, "tar", "--sparse", "-czf", dst, "-C", *lxcDir, name)
		if err != nil {
			_ = os.Remove(dst)
			reply(http.StatusInternalServerError, map[string]any{
				"ok": false, "error": "打包失败: " + err.Error() + " " + firstLine(out),
			})
			return
		}
		fi, _ := os.Stat(dst)
		var size int64
		if fi != nil {
			size = fi.Size()
		}
		// 自动轮转：只留最近几份，且总量不超上限（防止备份把磁盘吃满）
		pruned := pruneExports(exportKeepCount, exportMaxBytes)
		note := ""
		if frozen {
			note = "，备份期间容器已短暂冻结（连接未断）"
		}
		if len(pruned) > 0 {
			note += fmt.Sprintf("；已自动清理 %d 个旧备份（保留最近 %d 个，总量上限 %s）",
				len(pruned), exportKeepCount, humanSize(exportMaxBytes))
		}
		reply(200, map[string]any{
			"ok":      true,
			"message": fmt.Sprintf("已导出 %s（%s）%s，可下载留档", file, humanSize(size), note),
			"file":    file,
			"size":    size,
			"size_human": humanSize(size),
			"download": "/api/container/export?file=" + file,
		})
	}
}

// pruneExports 按「保留最近 keep 个 + 总量不超 maxBytes」清理旧备份，返回被删的文件名。
// 两个条件都满足才保留：先从最旧的删，直到数量与体积都合规。
func pruneExports(keep int, maxBytes int64) []string {
	all := listExports() // 已按时间倒序（新的在前）
	removed := []string{}
	var total int64
	for i, x := range all {
		total += x.Size
		if i < keep && total <= maxBytes {
			continue
		}
		if err := os.Remove(filepath.Join(exportDir, x.File)); err == nil {
			removed = append(removed, x.File)
			total -= x.Size
		}
	}
	return removed
}
