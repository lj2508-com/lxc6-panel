// 首页静态资源缓存：gzip 压缩 + ETag/304
//
// 首页内嵌了 xterm.js 等资源，明文约 420 KB。每次打开都全量传输太浪费，
// 这里在启动时一次性压好（约 100 KB），并用内容哈希做 ETag：
//   - 浏览器第二次打开带 If-None-Match → 直接 304，零字节
//   - 首次或内容变化 → 返回 gzip 流
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

var (
	indexOnce sync.Once
	indexGzip []byte // gzip 压缩后的首页
	indexETag string // 形如 "a1b2c3..."
	indexHSz  int    // 明文长度
)

// prepareIndex 预热：算 ETag + 压缩一次，避免首个请求付压缩成本
func prepareIndex() {
	indexOnce.Do(func() {
		indexHSz = len(indexHTML)
		sum := sha256.Sum256(indexHTML)
		indexETag = `"` + hex.EncodeToString(sum[:12]) + `"`

		var buf bytes.Buffer
		buf.Grow(indexHSz / 4)
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			return
		}
		if _, err := zw.Write(indexHTML); err != nil {
			return
		}
		if err := zw.Close(); err != nil {
			return
		}
		indexGzip = buf.Bytes()
	})
}

// acceptsGzip 只认明确写了 gzip 的（够用，不折腾 br/zstd）
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if strings.EqualFold(name, "gzip") {
			return true
		}
	}
	return false
}

// serveIndex 输出首页：优先 304，其次 gzip，最后明文
func serveIndex(w http.ResponseWriter, r *http.Request) {
	prepareIndex()

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Vary", "Accept-Encoding")
	// 内容不变就别让浏览器反复问；私有缓存（页面本身不含用户数据）
	h.Set("Cache-Control", "private, max-age=0, must-revalidate")
	if indexETag != "" {
		h.Set("ETag", indexETag)
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			for _, t := range strings.Split(inm, ",") {
				if strings.TrimSpace(t) == indexETag {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}

	if indexGzip != nil && acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(len(indexGzip)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(indexGzip)
		return
	}

	h.Set("Content-Length", strconv.Itoa(indexHSz))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(indexHTML)
}
