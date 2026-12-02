// 面板登录认证
//
// 两种模式：
//   - 已设置账号密码  → 浏览器必须用账号密码登录（会话 Cookie）
//   - 未设置账号密码  → 沿用 token 访问，并在界面上提示"设置账号密码"
//
// 密码用 PBKDF2-HMAC-SHA256（仅标准库实现）加盐存储，配置里不存明文。
package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pbkdf2Iter   = 120000
	sessionTTL   = 30 * 24 * time.Hour
	sessionName  = "wsess"
	minPassLen   = 6
	minUserLen   = 2
	hashPrefix   = "pbkdf2_sha256"
	cookieMaxAge = int(sessionTTL / time.Second)
)

// pbkdf2SHA256 标准库实现（RFC 8018），避免引入 golang.org/x/crypto
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	numBlocks := (keyLen + hLen - 1) / hLen
	var buf [4]byte
	dk := make([]byte, 0, numBlocks*hLen)
	for block := 1; block <= numBlocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(buf[:], uint32(block))
		prf.Write(buf[:])
		u := prf.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

// hashPassword 生成 pbkdf2_sha256$iter$salt$hash 形式
func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(password), salt, pbkdf2Iter, 32)
	return fmt.Sprintf("%s$%d$%s$%s", hashPrefix, pbkdf2Iter,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk)), nil
}

// verifyPassword 校验密码是否匹配存储的哈希
func verifyPassword(password, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != hashPrefix {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 || iter > 2000000 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got := pbkdf2SHA256([]byte(password), salt, iter, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// 会话签名：cookie 值 = 过期时间戳.hex(HMAC(sessionSecret, 时间戳))
func sessionValue(secret string, exp int64) string {
	ts := strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	return ts + "." + hex.EncodeToString(mac.Sum(nil))
}

func sessionValid(secret, val string) bool {
	if val == "" || secret == "" {
		return false
	}
	i := strings.LastIndex(val, ".")
	if i <= 0 {
		return false
	}
	ts, sig := val[:i], val[i+1:]
	exp, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	want := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(sig), []byte(want)) == 1
}

// ensureSessionSecret 保证有会话密钥（首次启动自动生成并写入配置）
func ensureSessionSecret() error {
	if strings.TrimSpace(cfg.SessionSecret) != "" {
		return nil
	}
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return err
	}
	cfg.SessionSecret = hex.EncodeToString(b)
	return writeConf()
}

// passwordSet 是否已配置账号密码
func passwordSet() bool {
	return strings.TrimSpace(cfg.PasswordHash) != "" && strings.TrimSpace(cfg.Username) != ""
}

// authOKEx 扩展版认证
//   - 已设置账号密码：接受有效会话 Cookie，或 Bearer/query token（保留给脚本与 CLI）
//   - 未设置：沿用 token
func authOKEx(r *http.Request) bool {
	if loggedIn(r) {
		return true
	}
	// session 未设置账号密码时，token 是唯一凭据；设置后 token 仍可用于脚本
	if *token != "" {
		if r.URL.Query().Get("t") == *token {
			return true
		}
		if r.Header.Get("Authorization") == "Bearer "+*token {
			return true
		}
		if c, err := r.Cookie("wt"); err == nil && c.Value == *token {
			return true
		}
		return false
	}
	// 没有 token 也没账号密码 → 全开放（旧行为）
	return true
}

// loggedIn 仅看会话；且必须当前仍配置了账号密码
// （否则删除账号密码后，残留的旧 Cookie 会一直有效）
func loggedIn(r *http.Request) bool {
	if !passwordSet() {
		return false
	}
	c, err := r.Cookie(sessionName)
	return err == nil && sessionValid(cfg.SessionSecret, c.Value)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request) {
	exp := time.Now().Add(sessionTTL).Unix()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionName,
		Value:    sessionValue(cfg.SessionSecret, exp),
		Path:     "/",
		HttpOnly: true,
		MaxAge:   cookieMaxAge,
		SameSite: http.SameSiteLaxMode,
	})
}

// handleAuthStatus 前端启动时查询：要不要弹登录框 / 要不要提示设账号密码
func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	li := loggedIn(r)
	ps := passwordSet()
	// 未登录但可用 token 访问时，也算"有访问权"，只是仍建议设置账号密码
	hasAccess := li || authOKEx(r)
	out := map[string]any{
		"password_set": ps,
		"logged_in":    li,
		"need_login":   ps && !li,
		"need_setup":   !ps && hasAccess,
	}
	// 用户名只给已登录的人——否则等于把一半凭证直接送给探测者
	if li {
		out["username"] = cfg.Username
	}
	_ = json.NewEncoder(w).Encode(out)
}

// handleAuthLogin 账号密码登录
func handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
	}
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !passwordSet() {
		fail(http.StatusBadRequest, "还没有设置账号密码，请先在面板里设置")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err := json.Unmarshal(body, &req); err != nil {
		fail(http.StatusBadRequest, "请求格式错误")
		return
	}
	ip := loginClientIP(r)
	if sec := loginLockedFor(ip); sec > 0 {
		fail(http.StatusTooManyRequests, fmt.Sprintf("尝试次数过多，请 %d 秒后再试", sec))
		return
	}

	userOK := subtle.ConstantTimeCompare([]byte(req.Username), []byte(cfg.Username)) == 1
	passOK := verifyPassword(req.Password, cfg.PasswordHash)
	if !userOK || !passOK {
		time.Sleep(400 * time.Millisecond) // 轻微延迟，降低暴力破解速度
		if lock := loginRecordFail(ip); lock > 0 {
			fail(http.StatusTooManyRequests,
				fmt.Sprintf("连续失败 %d 次，已锁定 %d 秒", loginMaxFails, lock))
			return
		}
		fail(http.StatusUnauthorized, "账号或密码不正确")
		return
	}
	loginReset(ip)
	if err := ensureSessionSecret(); err != nil {
		fail(http.StatusInternalServerError, "生成会话密钥失败: "+err.Error())
		return
	}
	setSessionCookie(w, r)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "登录成功", "username": cfg.Username})
}

// handleAuthLogout 退出登录
func handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "已退出"})
}

// handleAuthSetup 首次设置 / 修改账号密码
//   - 未设置时：允许直接设置（此时访问权已由 token 保证）
//   - 已设置时：必须是已登录状态（用旧密码或会话）
func handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
	}
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if passwordSet() && !loggedIn(r) {
		fail(http.StatusUnauthorized, "已设置账号密码，请先登录再修改")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err := json.Unmarshal(body, &req); err != nil {
		fail(http.StatusBadRequest, "请求格式错误")
		return
	}
	u := strings.TrimSpace(req.Username)
	p := req.Password
	if len(u) < minUserLen {
		fail(http.StatusBadRequest, fmt.Sprintf("账号至少 %d 个字符", minUserLen))
		return
	}
	if len(p) < minPassLen {
		fail(http.StatusBadRequest, fmt.Sprintf("密码至少 %d 位", minPassLen))
		return
	}
	h, err := hashPassword(p)
	if err != nil {
		fail(http.StatusInternalServerError, "密码处理失败: "+err.Error())
		return
	}
	cfg.Username = u
	cfg.PasswordHash = h
	if err := ensureSessionSecret(); err != nil {
		fail(http.StatusInternalServerError, "会话密钥生成失败: "+err.Error())
		return
	}
	if err := writeConf(); err != nil {
		fail(http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	setSessionCookie(w, r)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "账号密码已保存，下次访问需用它登录", "username": u})
}


// ---------------- 登录失败限速 ----------------
//
// 规则：同一 IP 在 loginWindow 内失败达到 loginMaxFails 次即锁定，
// 之后每次继续失败锁定时长翻倍（上限 loginMaxLock）。
// 登录成功立刻清零。目的是挡住暴力猜密码，同时不误伤正常用户。

const (
	loginMaxFails = 5                // 允许的连续失败次数
	loginWindow   = 10 * time.Minute // 计数窗口
	loginBaseLock = 60 * time.Second // 首次锁定时长
	loginMaxLock  = 15 * time.Minute // 最长锁定
)

type loginState struct {
	fails   int
	firstAt time.Time
	lockTo  time.Time // 锁定到这个时刻
	locks   int       // 已被锁定过几次（用于翻倍）
	lastAt  time.Time
}

var (
	loginMu    sync.Mutex
	loginState_ = map[string]*loginState{}
)

// loginClientIP 取客户端地址（直连场景用 RemoteAddr；去掉端口）
func loginClientIP(r *http.Request) string {
	addr := r.RemoteAddr
	if i := strings.LastIndexByte(addr, ':'); i > 0 {
		// 注意 IPv6 带方括号的情况：[::1]:1234
		if strings.HasPrefix(addr, "[") {
			if j := strings.LastIndex(addr, "]"); j > 0 {
				addr = strings.TrimSuffix(addr[1:j], "]")
			}
		} else {
			addr = addr[:i]
		}
	}
	addr = strings.Trim(addr, "[]")
	if addr == "" {
		addr = "unknown"
	}
	return addr
}

// loginLockedFor 返回还要锁多少秒；0 表示没锁
func loginLockedFor(ip string) int {
	loginMu.Lock()
	defer loginMu.Unlock()
	if st, ok := loginState_[ip]; ok {
		if d := time.Until(st.lockTo); d > 0 {
			return int(d.Seconds()) + 1
		}
	}
	return 0
}

// loginRecordFail 记录一次失败，返回本次应等待的秒数（0 = 还没锁）
func loginRecordFail(ip string) int {
	loginMu.Lock()
	defer loginMu.Unlock()

	now := time.Now()
	st, ok := loginState_[ip]
	if !ok {
		st = &loginState{firstAt: now}
		loginState_[ip] = st
	}
	// 窗口过期则重新计数
	if now.Sub(st.firstAt) > loginWindow {
		st.fails = 0
		st.firstAt = now
	}
	st.fails++
	st.lastAt = now

	if st.fails >= loginMaxFails {
		st.locks++
		lock := loginBaseLock
		for i := 1; i < st.locks; i++ {
			lock *= 2
			if lock >= loginMaxLock {
				lock = loginMaxLock
				break
			}
		}
		st.lockTo = now.Add(lock)
		st.fails = 0
		st.firstAt = now
		return int(lock.Seconds())
	}
	return 0
}

// loginReset 登录成功后清掉记录
func loginReset(ip string) {
	loginMu.Lock()
	delete(loginState_, ip)
	loginMu.Unlock()
}

// loginCleanup 定期清理过期记录，避免 map 无限增长
func loginCleanup() {
	loginMu.Lock()
	defer loginMu.Unlock()
	now := time.Now()
	for ip, st := range loginState_ {
		if now.Sub(st.lastAt) > 24*time.Hour && now.After(st.lockTo) {
			delete(loginState_, ip)
		}
	}
}

func init() {
	go func() {
		for {
			time.Sleep(time.Hour)
			loginCleanup()
		}
	}()
}
