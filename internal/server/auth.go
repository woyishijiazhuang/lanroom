package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	cookieDevice       = "lr_device"
	cookieAdmin        = "lr_admin"
	deviceCookieMaxAge = 365 * 24 * 3600
	adminCookieMaxAge  = 30 * 24 * 3600
)

type authError struct {
	Status  int
	Code    string
	Message string
}

func (e *authError) Error() string { return e.Message }

var (
	errUnauthorized = &authError{http.StatusUnauthorized, "unauthorized", "尚未加入房间"}
	errKicked       = &authError{http.StatusForbidden, "kicked", "你已被移出房间"}
	errForbidden    = &authError{http.StatusForbidden, "forbidden", "仅房主本机可操作"}
)

func writeAuthError(w http.ResponseWriter, err error) {
	var ae *authError
	if errors.As(err, &ae) {
		writeJSONError(w, ae.Status, ae.Code, ae.Message)
		return
	}
	writeJSONError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			log.Printf("write json: %v", err)
		}
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": code, "message": message})
}

// decodeJSON decodes a small JSON request body.
func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func setDeviceCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieDevice,
		Value:    token,
		Path:     "/",
		MaxAge:   deviceCookieMaxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func setAdminCookie(w http.ResponseWriter, adminKey string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieAdmin,
		Value:    adminKey,
		Path:     "/",
		MaxAge:   adminCookieMaxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// authenticate resolves the caller: loopback + admin cookie => host; device cookie => device (unless kicked).
func (s *Server) authenticate(r *http.Request) (*Participant, error) {
	if isLoopbackRequest(r) && isLoopbackHost(r.Host) {
		if c, err := r.Cookie(cookieAdmin); err == nil && c.Value != "" {
			if rs, err := s.store.GetSettings(); err == nil && constantTimeEqual(c.Value, rs.AdminKey) {
				return &Participant{Type: "host", ID: "host", Nickname: "房主"}, nil
			}
		}
	}
	if c, err := r.Cookie(cookieDevice); err == nil && c.Value != "" {
		d, err := s.store.GetDeviceByAuthHash(sha256Hex(c.Value))
		if err != nil {
			return nil, err
		}
		if d != nil {
			if d.State == DeviceStateKicked {
				return nil, errKicked
			}
			muted, mu := d.MutedState(nowMs())
			return &Participant{Type: "device", ID: d.ID, Nickname: d.Nickname, Muted: muted, MutedUntil: mu}, nil
		}
	}
	return nil, errUnauthorized
}

// requireAdmin enforces loopback + admin session. It ignores device cookies.
func (s *Server) requireAdmin(r *http.Request) (*Participant, error) {
	if !isLoopbackRequest(r) || !isLoopbackHost(r.Host) {
		return nil, errForbidden
	}
	c, err := r.Cookie(cookieAdmin)
	if err != nil || c.Value == "" {
		return nil, errForbidden
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		return nil, err
	}
	if !constantTimeEqual(c.Value, rs.AdminKey) {
		return nil, errForbidden
	}
	return &Participant{Type: "host", ID: "host", Nickname: "房主"}, nil
}

func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (*Participant, bool) {
	p, err := s.authenticate(r)
	if err != nil {
		writeAuthError(w, err)
		return nil, false
	}
	return p, true
}

func (s *Server) requireAdminUser(w http.ResponseWriter, r *http.Request) (*Participant, bool) {
	p, err := s.requireAdmin(r)
	if err != nil {
		writeAuthError(w, err)
		return nil, false
	}
	return p, true
}

// canSend checks whether a participant may send messages/files. Muted devices cannot.
func canSend(p *Participant) error {
	if p == nil {
		return errUnauthorized
	}
	if p.Type == "device" && p.Muted {
		if p.MutedUntil != nil && *p.MutedUntil > 0 {
			return &authError{http.StatusForbidden, "muted", "你已被禁言，解除时间：" + time.UnixMilli(*p.MutedUntil).Format("15:04")}
		}
		return &authError{http.StatusForbidden, "muted", "你已被禁言，暂时无法发送消息或上传文件"}
	}
	return nil
}

// ---------- rate limiter ----------

type Limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func NewLimiter() *Limiter { return &Limiter{hits: make(map[string][]time.Time)} }

func (l *Limiter) Allow(key string, limit int, window time.Duration) bool {
	now := time.Now()
	cutoff := now.Add(-window)
	l.mu.Lock()
	defer l.mu.Unlock()
	arr := l.hits[key]
	keep := arr[:0]
	for _, t := range arr {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	if len(keep) >= limit {
		l.hits[key] = keep
		return false
	}
	keep = append(keep, now)
	l.hits[key] = keep
	if len(l.hits) > 5000 {
		for k, v := range l.hits {
			if len(v) == 0 || v[len(v)-1].Before(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	return true
}

// ---------- handlers ----------

type joinRequest struct {
	InviteCode string `json:"invite"`
	Nickname   string `json:"nickname"`
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.Allow("join:"+remoteIP(r), 20, time.Minute) {
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "尝试过于频繁，请稍后再试")
		return
	}
	var req joinRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取房间设置失败")
		return
	}
	if req.InviteCode == "" || !constantTimeEqual(strings.TrimSpace(req.InviteCode), rs.InviteCode) {
		writeJSONError(w, http.StatusForbidden, "invalid_invite", "邀请链接无效或已失效，请向房主重新扫码")
		return
	}
	nickname := cleanNickname(req.Nickname)
	if nickname == "" {
		nickname = randomNickname()
	}
	authToken := randomToken(32)
	recoveryToken := randomToken(32)
	ua := r.UserAgent()
	if len(ua) > 300 {
		ua = ua[:300]
	}
	d, err := s.store.CreateDevice(nickname, sha256Hex(authToken), sha256Hex(recoveryToken), remoteIP(r), ua)
	if err != nil {
		log.Printf("create device: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "创建设备失败")
		return
	}
	setDeviceCookie(w, authToken)
	muted, mu := d.MutedState(nowMs())
	writeJSON(w, http.StatusOK, map[string]any{
		"me":             Participant{Type: "device", ID: d.ID, Nickname: d.Nickname, Muted: muted, MutedUntil: mu},
		"room":           rs.Public(),
		"recovery_token": recoveryToken,
	})
}

type recoverRequest struct {
	DeviceID      string `json:"device_id"`
	RecoveryToken string `json:"recovery_token"`
}

func (s *Server) handleRecover(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.Allow("recover:"+remoteIP(r), 20, time.Minute) {
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "尝试过于频繁，请稍后再试")
		return
	}
	var req recoverRequest
	if err := decodeJSON(r, &req); err != nil || req.DeviceID == "" || req.RecoveryToken == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	d, err := s.store.GetDeviceByID(req.DeviceID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	if d == nil {
		writeJSONError(w, http.StatusUnauthorized, "recover_failed", "无法恢复设备身份")
		return
	}
	if d.State == DeviceStateKicked {
		writeJSONError(w, http.StatusForbidden, "kicked", "你已被移出房间")
		return
	}
	oldHash := sha256Hex(req.RecoveryToken)
	if d.RecoveryTokenHash == "" || !constantTimeEqual(d.RecoveryTokenHash, oldHash) {
		writeJSONError(w, http.StatusUnauthorized, "recover_failed", "无法恢复设备身份")
		return
	}
	newAuth := randomToken(32)
	newRecovery := randomToken(32)
	ok, err := s.store.RecoverDeviceTokens(d.ID, oldHash, sha256Hex(newAuth), sha256Hex(newRecovery), remoteIP(r))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "恢复设备失败")
		return
	}
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "recover_failed", "无法恢复设备身份")
		return
	}
	setDeviceCookie(w, newAuth)
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取房间设置失败")
		return
	}
	muted, mu := d.MutedState(nowMs())
	writeJSON(w, http.StatusOK, map[string]any{
		"me":             Participant{Type: "device", ID: d.ID, Nickname: d.Nickname, Muted: muted, MutedUntil: mu},
		"room":           rs.Public(),
		"recovery_token": newRecovery,
	})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, err := s.authenticate(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取房间设置失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"me": p, "room": rs.Public()})
}

// ---------- host browser bootstrap ----------

func (s *Server) handleHostAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLoopbackRequest(r) || !isLoopbackHost(r.Host) {
		http.Error(w, "仅房主本机可访问", http.StatusForbidden)
		return
	}
	k := r.URL.Query().Get("k")
	s.launchMu.Lock()
	expected := s.launchToken
	s.launchMu.Unlock()
	if k == "" || expected == "" || !constantTimeEqual(k, expected) {
		s.serveForbiddenPage(w, "控制台入口已失效", "请重新运行 LanRoom 程序，它会重新打开带有有效入口的浏览器页面。")
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		http.Error(w, "读取设置失败", http.StatusInternalServerError)
		return
	}
	setAdminCookie(w, rs.AdminKey)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/host", http.StatusSeeOther)
}

func (s *Server) handleLocalRelaunch(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) || !isLoopbackHost(r.Host) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "仅本机可用")
		return
	}
	token := randomToken(24)
	s.launchMu.Lock()
	s.launchToken = token
	s.launchMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"url": fmt.Sprintf("http://127.0.0.1:%d/auth/host?k=%s", s.cfg.Port, token),
	})
}

func (s *Server) setLaunchToken(token string) {
	s.launchMu.Lock()
	s.launchToken = token
	s.launchMu.Unlock()
}

func (s *Server) getLaunchToken() string {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	return s.launchToken
}
