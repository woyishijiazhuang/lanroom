package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testLoopback = "127.0.0.1:43210"
	testLANHost  = "http://192.168.10.5:8787"
	testRemoteA  = "192.168.10.101:50001"
	testRemoteB  = "192.168.10.102:50002"
)

type testEnv struct {
	t        *testing.T
	srv      *Server
	dataDir  string
	invite   string
	adminKey string
	launch   string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	launch := "test-launch-token"
	srv, err := NewServer(Config{Port: 8787, DataDir: dir, LaunchToken: launch})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	rs, err := srv.store.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	return &testEnv{t: t, srv: srv, dataDir: dir, invite: rs.InviteCode, adminKey: rs.AdminKey, launch: launch}
}

func (e *testEnv) lanURL(path string) string { return testLANHost + path }

// req performs a request directly against the handler with a chosen RemoteAddr/Host to simulate LAN clients.
func (e *testEnv) req(method, target, remote string, cookies []*http.Cookie, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	req.RemoteAddr = remote
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-LanRoom", "1")
	}
	for k, v := range headers {
		if v == "-" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) hostCookie() *http.Cookie {
	e.t.Helper()
	rec := e.req(http.MethodGet, fmt.Sprintf("http://127.0.0.1:8787/auth/host?k=%s", e.launch), testLoopback, nil, nil, nil)
	if rec.Code != http.StatusSeeOther {
		e.t.Fatalf("host auth status = %d, body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieAdmin {
			return c
		}
	}
	e.t.Fatalf("host auth did not set %s cookie", cookieAdmin)
	return nil
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func jsonMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode json (status %d): %v; body=%s", rec.Code, err, rec.Body.String())
	}
	return m
}

type joinResult struct {
	Cookie        *http.Cookie
	DeviceID      string
	Nickname      string
	RecoveryToken string
}

func (e *testEnv) joinWithInvite(invite, nickname, remote string) (*httptest.ResponseRecorder, *joinResult) {
	payload, _ := json.Marshal(map[string]string{"invite": invite, "nickname": nickname})
	rec := e.req(http.MethodPost, e.lanURL("/api/join"), remote, nil, payload, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	m := jsonMap(e.t, rec)
	me := m["me"].(map[string]any)
	res := &joinResult{
		Cookie:        findCookie(rec.Result().Cookies(), cookieDevice),
		DeviceID:      me["id"].(string),
		Nickname:      me["nickname"].(string),
		RecoveryToken: m["recovery_token"].(string),
	}
	if res.Cookie == nil {
		e.t.Fatalf("join response missing device cookie")
	}
	return rec, res
}

func (e *testEnv) join(nickname, remote string) *joinResult {
	e.t.Helper()
	rec, res := e.joinWithInvite(e.invite, nickname, remote)
	if rec.Code != http.StatusOK || res == nil {
		e.t.Fatalf("join failed: %d %s", rec.Code, rec.Body.String())
	}
	return res
}

func (e *testEnv) adminReq(method, path string, admin *http.Cookie, body []byte) *httptest.ResponseRecorder {
	e.t.Helper()
	var hdr map[string]string
	if body != nil {
		hdr = map[string]string{"Content-Type": "application/json"}
	}
	return e.req(method, "http://127.0.0.1:8787"+path, testLoopback, []*http.Cookie{admin}, body, hdr)
}

func (e *testEnv) setSettings(admin *http.Cookie, ttl, maxFile, total int64) {
	e.t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"room_name": "测试房间", "file_ttl_seconds": ttl, "max_file_size": maxFile, "total_storage": total,
	})
	rec := e.adminReq(http.MethodPut, "/api/admin/settings", admin, payload)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("update settings: %d %s", rec.Code, rec.Body.String())
	}
}

// ---------- websocket test helpers ----------

type wsTestClient struct {
	t    *testing.T
	conn *websocket.Conn
}

func wsDial(e *testEnv, baseURL, cookieName, cookieValue string) *wsTestClient {
	e.t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws"
	hdr := http.Header{}
	hdr.Set("Cookie", fmt.Sprintf("%s=%s", cookieName, cookieValue))
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		e.t.Fatalf("ws dial failed: %v (status %d)", err, status)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return &wsTestClient{t: e.t, conn: conn}
}

func (c *wsTestClient) send(v any) {
	c.t.Helper()
	if err := c.conn.WriteJSON(v); err != nil {
		c.t.Fatalf("ws write: %v", err)
	}
}

func (c *wsTestClient) read(timeout time.Duration) map[string]any {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		c.t.Fatalf("ws read: %v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal(data, &ev); err != nil {
		c.t.Fatalf("ws decode: %v (%s)", err, string(data))
	}
	return ev
}

func (c *wsTestClient) waitFor(timeout time.Duration, match func(map[string]any) bool) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ev := c.read(time.Until(deadline))
		if match(ev) {
			return ev
		}
	}
	c.t.Fatalf("timed out waiting for matching ws event")
	return nil
}

func (c *wsTestClient) sync() map[string]any {
	c.t.Helper()
	c.send(map[string]any{"type": "sync"})
	return c.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "sync" })
}

func (c *wsTestClient) waitMessage(timeout time.Duration, text string) map[string]any {
	c.t.Helper()
	return c.waitFor(timeout, func(ev map[string]any) bool {
		if ev["type"] != "message" {
			return false
		}
		m, _ := ev["message"].(map[string]any)
		return m != nil && m["text"] == text
	})
}

// ---------- tests ----------

func TestHostAuthAndAdminBoundary(t *testing.T) {
	e := newTestEnv(t)

	// /host requires loopback + admin cookie
	rec := e.req(http.MethodGet, "http://127.0.0.1:8787/host", testLoopback, nil, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("/host without cookie = %d, want 403", rec.Code)
	}

	// bad launch token
	rec = e.req(http.MethodGet, "http://127.0.0.1:8787/auth/host?k=wrong", testLoopback, nil, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad launch token = %d, want 403", rec.Code)
	}

	// non-loopback request cannot use host auth even with correct launch token
	rec = e.req(http.MethodGet, e.lanURL("/auth/host?k="+e.launch), testRemoteA, nil, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("host auth from LAN = %d, want 403", rec.Code)
	}

	admin := e.hostCookie()
	if admin.HttpOnly != true || admin.SameSite != http.SameSiteStrictMode {
		t.Fatalf("admin cookie not hardened: %+v", admin)
	}

	rec = e.req(http.MethodGet, "http://127.0.0.1:8787/host", testLoopback, []*http.Cookie{admin}, nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "LanRoom") {
		t.Fatalf("/host with admin cookie = %d", rec.Code)
	}

	rec = e.adminReq(http.MethodGet, "/api/admin/overview", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview = %d %s", rec.Code, rec.Body.String())
	}
	ov := jsonMap(t, rec)
	if ov["invite_code"] != e.invite {
		t.Fatalf("overview invite_code mismatch")
	}

	// LAN request even with the admin cookie must be rejected
	rec = e.req(http.MethodGet, e.lanURL("/api/admin/overview"), testRemoteA, []*http.Cookie{admin}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("overview from LAN = %d, want 403", rec.Code)
	}
	rec = e.req(http.MethodGet, e.lanURL("/host"), testRemoteA, []*http.Cookie{admin}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("/host from LAN = %d, want 403", rec.Code)
	}

	// CSRF-style protections for mutating admin endpoints (these requests must all be rejected, so the invite stays valid).
	rec2 := e.req(http.MethodPost, "http://127.0.0.1:8787/api/admin/invite/rotate", testLoopback, []*http.Cookie{admin}, nil, map[string]string{"X-LanRoom": "-"})
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("admin POST without X-LanRoom = %d, want 403", rec2.Code)
	}
	rec3 := e.req(http.MethodPost, "http://127.0.0.1:8787/api/admin/invite/rotate", testLoopback, []*http.Cookie{admin}, nil, map[string]string{"Origin": "http://evil.example"})
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("admin POST with evil Origin = %d, want 403", rec3.Code)
	}

	// logged-in device cannot access admin APIs, even from loopback
	dev := e.join("小明", testRemoteA)
	rec = e.req(http.MethodGet, "http://127.0.0.1:8787/api/admin/devices", testLoopback, []*http.Cookie{dev.Cookie}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("device calling admin API from loopback = %d, want 403", rec.Code)
	}

	// local relaunch endpoint requires a custom header and loopback
	rec = e.req(http.MethodPost, "http://127.0.0.1:8787/api/local/relaunch", testLoopback, nil, nil, map[string]string{"X-LanRoom": "-"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("relaunch without header = %d, want 403", rec.Code)
	}
	rec = e.req(http.MethodPost, "http://127.0.0.1:8787/api/local/relaunch", testLoopback, nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("relaunch = %d %s", rec.Code, rec.Body.String())
	}
	newURL := jsonMap(t, rec)["url"].(string)
	if !strings.Contains(newURL, "/auth/host?k=") {
		t.Fatalf("unexpected relaunch url: %s", newURL)
	}
}

func TestJoinAndDeviceRecovery(t *testing.T) {
	e := newTestEnv(t)

	// invalid invite
	rec, _ := e.joinWithInvite("wrong-code", "小明", testRemoteA)
	if rec.Code != http.StatusForbidden || jsonMap(t, rec)["error"] != "invalid_invite" {
		t.Fatalf("invalid invite = %d %s", rec.Code, rec.Body.String())
	}

	// auto nickname when blank
	a := e.join("   ", testRemoteA)
	if !strings.HasPrefix(a.Nickname, "访客-") || len([]rune(a.Nickname)) != 7 {
		t.Fatalf("auto nickname = %q", a.Nickname)
	}
	if a.Cookie.HttpOnly != true || a.Cookie.SameSite != http.SameSiteLaxMode || a.Cookie.MaxAge <= 0 {
		t.Fatalf("device cookie not hardened: %+v", a.Cookie)
	}

	// /api/me works via LAN
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("me = %d %s", rec.Code, rec.Body.String())
	}
	me := jsonMap(t, rec)["me"].(map[string]any)
	if me["id"] != a.DeviceID || me["nickname"] != a.Nickname || me["muted"] != false {
		t.Fatalf("unexpected me: %v", me)
	}

	// custom nickname, trimmed and sanitized
	b := e.join("  小红  ", testRemoteB)
	if b.Nickname != "小红" {
		t.Fatalf("nickname = %q", b.Nickname)
	}

	// recovery without cookie: rotates both secrets
	payload, _ := json.Marshal(map[string]string{"device_id": b.DeviceID, "recovery_token": b.RecoveryToken})
	rec = e.req(http.MethodPost, e.lanURL("/api/device/recover"), testRemoteB, nil, payload, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("recover = %d %s", rec.Code, rec.Body.String())
	}
	rm := jsonMap(t, rec)
	newCookie := findCookie(rec.Result().Cookies(), cookieDevice)
	newRecovery := rm["recovery_token"].(string)
	if newCookie == nil || newCookie.Value == b.Cookie.Value || newRecovery == b.RecoveryToken {
		t.Fatalf("recovery did not rotate credentials")
	}
	// old cookie no longer valid
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old cookie after recovery = %d, want 401", rec.Code)
	}
	// new cookie works and keeps device identity
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteB, []*http.Cookie{newCookie}, nil, nil)
	if rec.Code != http.StatusOK || jsonMap(t, rec)["me"].(map[string]any)["id"] != b.DeviceID {
		t.Fatalf("new cookie failed after recovery: %d %s", rec.Code, rec.Body.String())
	}
	// old recovery token cannot be replayed
	payload2, _ := json.Marshal(map[string]string{"device_id": b.DeviceID, "recovery_token": b.RecoveryToken})
	rec = e.req(http.MethodPost, e.lanURL("/api/device/recover"), testRemoteB, nil, payload2, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed recovery token = %d, want 401", rec.Code)
	}
	// wrong device id
	payload3, _ := json.Marshal(map[string]string{"device_id": "nope", "recovery_token": b.RecoveryToken})
	rec = e.req(http.MethodPost, e.lanURL("/api/device/recover"), testRemoteB, nil, payload3, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("recover unknown device = %d, want 401", rec.Code)
	}

	// join requires custom header (CSRF hardening)
	payload4, _ := json.Marshal(map[string]string{"invite": e.invite, "nickname": "x"})
	rec = e.req(http.MethodPost, e.lanURL("/api/join"), testRemoteA, nil, payload4, map[string]string{"Content-Type": "application/json", "X-LanRoom": "-"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("join without X-LanRoom = %d, want 403", rec.Code)
	}
}

func TestTextChatWSAndDeletion(t *testing.T) {
	e := newTestEnv(t)
	a := e.join("小明", testRemoteA)
	b := e.join("小红", testRemoteB)
	admin := e.hostCookie()

	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()

	wsA := wsDial(e, ts.URL, cookieDevice, a.Cookie.Value)
	syncA := wsA.sync()
	if syncA["me"].(map[string]any)["id"] != a.DeviceID {
		t.Fatalf("sync me mismatch: %v", syncA["me"])
	}
	wsB := wsDial(e, ts.URL, cookieDevice, b.Cookie.Value)
	syncB := wsB.sync()
	if syncB["me"].(map[string]any)["nickname"] != "小红" {
		t.Fatalf("sync B me mismatch")
	}
	online := syncB["online"].([]any)
	if len(online) < 2 {
		t.Fatalf("expected at least 2 online participants, got %v", online)
	}
	wsHost := wsDial(e, ts.URL, cookieAdmin, admin.Value)
	hostSync := wsHost.sync()
	if hostSync["me"].(map[string]any)["type"] != "host" {
		t.Fatalf("host ws me mismatch: %v", hostSync["me"])
	}

	// A sends text; everyone receives it.
	wsA.send(map[string]any{"type": "send", "client_msg_id": "cm-1", "text": "你好 LanRoom <script>alert(1)</script>"})
	evA := wsA.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "message" })
	evB := wsB.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "message" })
	evH := wsHost.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "message" })
	for _, ev := range []map[string]any{evA, evB, evH} {
		m := ev["message"].(map[string]any)
		if m["seq"].(float64) != 1 || m["sender_id"] != a.DeviceID || m["sender_name"] != "小明" || m["kind"] != "text" {
			t.Fatalf("unexpected message event: %v", m)
		}
		if m["text"] != "你好 LanRoom <script>alert(1)</script>" {
			t.Fatalf("message text changed: %v", m["text"])
		}
		if m["client_msg_id"] != "cm-1" {
			t.Fatalf("client_msg_id missing")
		}
	}

	// Idempotent retry: same client_msg_id must not create a second row.
	wsA.send(map[string]any{"type": "send", "client_msg_id": "cm-1", "text": "你好 LanRoom <script>alert(1)</script>"})
	dupEv := wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "message" {
			return false
		}
		m, _ := ev["message"].(map[string]any)
		return m != nil && m["text"] == "你好 LanRoom <script>alert(1)</script>"
	})
	if dupEv["message"].(map[string]any)["seq"].(float64) != 1 {
		t.Fatalf("duplicate send created a new seq: %v", dupEv)
	}
	rec := e.req(http.MethodGet, e.lanURL("/api/messages"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list messages = %d", rec.Code)
	}
	if got := len(jsonMap(t, rec)["messages"].([]any)); got != 1 {
		t.Fatalf("message count after duplicate = %d, want 1", got)
	}

	// Host sends via WS; B receives as host with "房主".
	wsHost.send(map[string]any{"type": "send", "client_msg_id": "host-1", "text": "房主消息"})
	hm := wsB.waitMessage(3*time.Second, "房主消息")
	hmMsg := hm["message"].(map[string]any)
	if hmMsg["sender_type"] != "host" || hmMsg["sender_name"] != "房主" || hmMsg["seq"].(float64) != 2 {
		t.Fatalf("unexpected host message: %v", hmMsg)
	}
	_ = wsA.waitMessage(3*time.Second, "房主消息")
	_ = wsHost.waitMessage(3*time.Second, "房主消息")

	// B replies; A receives.
	wsB.send(map[string]any{"type": "send", "client_msg_id": "b-1", "text": "收到！"})
	bm := wsA.waitMessage(3*time.Second, "收到！")
	if bm["message"].(map[string]any)["seq"].(float64) != 3 {
		t.Fatalf("message seq = %v, want 3", bm["message"].(map[string]any)["seq"])
	}
	_ = wsB.waitMessage(3*time.Second, "收到！")
	_ = wsHost.waitMessage(3*time.Second, "收到！")

	// Empty and overlong messages are rejected with an error addressed to the sender only.
	wsA.send(map[string]any{"type": "send", "client_msg_id": "empty-1", "text": "   "})
	errEv := wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "error" && ev["client_msg_id"] == "empty-1"
	})
	if errEv["code"] != "empty_message" {
		t.Fatalf("empty error = %v", errEv)
	}
	longText := strings.Repeat("长", MaxMessageRunes+1)
	wsA.send(map[string]any{"type": "send", "client_msg_id": "long-1", "text": longText})
	errEv = wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "error" && ev["client_msg_id"] == "long-1"
	})
	if errEv["code"] != "message_too_long" {
		t.Fatalf("long error = %v", errEv)
	}

	// Pagination: insert one more, then request pages of 2.
	wsB.send(map[string]any{"type": "send", "client_msg_id": "b-2", "text": "第四条"})
	_ = wsA.waitMessage(3*time.Second, "第四条")
	_ = wsB.waitMessage(3*time.Second, "第四条")
	_ = wsHost.waitMessage(3*time.Second, "第四条")

	rec = e.req(http.MethodGet, e.lanURL("/api/messages?limit=2"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	page1 := jsonMap(t, rec)
	msgs1 := page1["messages"].([]any)
	if len(msgs1) != 2 || msgs1[0].(map[string]any)["seq"].(float64) != 3 || msgs1[1].(map[string]any)["seq"].(float64) != 4 || page1["has_more"] != true {
		t.Fatalf("page1 unexpected: %v", page1)
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/messages?limit=2&before_seq=3"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	page2 := jsonMap(t, rec)
	msgs2 := page2["messages"].([]any)
	if len(msgs2) != 2 || msgs2[0].(map[string]any)["seq"].(float64) != 1 || msgs2[1].(map[string]any)["seq"].(float64) != 2 || page2["has_more"] != false {
		t.Fatalf("page2 unexpected: %v", page2)
	}

	// B cannot delete A's message.
	rec = e.req(http.MethodDelete, e.lanURL("/api/messages/1"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("B deleting A's message = %d, want 403", rec.Code)
	}
	// A deletes own message; all receive tombstone update without text.
	rec = e.req(http.MethodDelete, e.lanURL("/api/messages/1"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete own message = %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range []*wsTestClient{wsA, wsB, wsHost} {
		upd := c.waitFor(3*time.Second, func(ev map[string]any) bool {
			if ev["type"] != "message_updated" {
				return false
			}
			m, _ := ev["message"].(map[string]any)
			return m != nil && m["seq"].(float64) == 1
		})
		um := upd["message"].(map[string]any)
		if um["deleted"] != true || um["text"] != "" || um["file"] != nil {
			t.Fatalf("tombstone leaked data: %v", um)
		}
	}
	// Host can delete B's message.
	rec = e.adminReq(http.MethodDelete, "/api/messages/3", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("host delete = %d %s", rec.Code, rec.Body.String())
	}
	// Unauthenticated REST access is rejected.
	rec = e.req(http.MethodGet, e.lanURL("/api/messages"), testRemoteA, nil, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("messages without cookie = %d, want 401", rec.Code)
	}
}

func TestMuteKickPermissions(t *testing.T) {
	e := newTestEnv(t)
	a := e.join("小明", testRemoteA)
	b := e.join("小红", testRemoteB)
	admin := e.hostCookie()
	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()

	wsA := wsDial(e, ts.URL, cookieDevice, a.Cookie.Value)
	wsA.sync()
	wsB := wsDial(e, ts.URL, cookieDevice, b.Cookie.Value)
	wsB.sync()
	wsHost := wsDial(e, ts.URL, cookieAdmin, admin.Value)
	wsHost.sync()

	// Mute A for 10 minutes.
	rec := e.adminReq(http.MethodPost, "/api/admin/devices/"+a.DeviceID+"/mute", admin, []byte(`{"duration_minutes":10}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("mute = %d %s", rec.Code, rec.Body.String())
	}
	dto := jsonMap(t, rec)["device"].(map[string]any)
	if dto["muted"] != true || dto["muted_until"].(float64) <= float64(nowMs()) {
		t.Fatalf("mute response unexpected: %v", dto)
	}
	upd := wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "you_updated" && ev["me"].(map[string]any)["muted"] == true
	})
	if upd["me"].(map[string]any)["muted_until"] == nil {
		t.Fatalf("muted_until missing in you_updated")
	}
	// WS text is rejected while muted.
	wsA.send(map[string]any{"type": "send", "client_msg_id": "muted-1", "text": "能发吗"})
	errEv := wsA.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "error" && ev["client_msg_id"] == "muted-1" })
	if errEv["code"] != "muted" {
		t.Fatalf("muted send error = %v", errEv)
	}
	// Upload init is rejected while muted.
	initBody := []byte(`{"name":"a.txt","size":5,"mime":"text/plain","kind":"file"}`)
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads"), testRemoteA, []*http.Cookie{a.Cookie}, initBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden || jsonMap(t, rec)["error"] != "muted" {
		t.Fatalf("muted upload init = %d %s", rec.Code, rec.Body.String())
	}
	// Muted device can still read history.
	rec = e.req(http.MethodGet, e.lanURL("/api/messages"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("muted read = %d, want 200", rec.Code)
	}
	// Admin device list shows muted.
	rec = e.adminReq(http.MethodGet, "/api/admin/devices", admin, nil)
	devs := jsonMap(t, rec)["devices"].([]any)
	var mutedSeen bool
	for _, d := range devs {
		dm := d.(map[string]any)
		if dm["muted"] == true {
			mutedSeen = true
		}
	}
	if !mutedSeen {
		t.Fatalf("muted device missing from admin list")
	}

	// Unmute; A can send again.
	rec = e.adminReq(http.MethodPost, "/api/admin/devices/"+a.DeviceID+"/unmute", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unmute = %d", rec.Code)
	}
	_ = wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "you_updated" && ev["me"].(map[string]any)["muted"] == false
	})
	wsA.send(map[string]any{"type": "send", "client_msg_id": "ok-1", "text": "解禁了"})
	_ = wsB.waitMessage(3*time.Second, "解禁了")
	_ = wsA.waitMessage(3*time.Second, "解禁了")
	_ = wsHost.waitMessage(3*time.Second, "解禁了")

	// Mute until manually unmuted (0).
	rec = e.adminReq(http.MethodPost, "/api/admin/devices/"+a.DeviceID+"/mute", admin, []byte(`{"duration_minutes":0}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("mute forever = %d", rec.Code)
	}
	dto = jsonMap(t, rec)["device"].(map[string]any)
	if dto["muted"] != true || dto["muted_until"].(float64) != 0 {
		t.Fatalf("mute forever unexpected: %v", dto)
	}
	_ = wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "you_updated" && ev["me"].(map[string]any)["muted"] == true
	})

	// Rename B (live update + presence).
	rec = e.adminReq(http.MethodPatch, "/api/admin/devices/"+b.DeviceID, admin, []byte(`{"nickname":"小红改名"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body.String())
	}
	_ = wsB.waitFor(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "you_updated" && ev["me"].(map[string]any)["nickname"] == "小红改名"
	})
	wsB.send(map[string]any{"type": "send", "client_msg_id": "rename-1", "text": "新名字"})
	rm := wsHost.waitMessage(3*time.Second, "新名字")
	if rm["message"].(map[string]any)["sender_name"] != "小红改名" {
		t.Fatalf("message sender_name not updated: %v", rm["message"])
	}

	// Kick A: ws receives session_revoked then closes; credentials revoked.
	rec = e.adminReq(http.MethodPost, "/api/admin/devices/"+a.DeviceID+"/kick", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("kick = %d %s", rec.Code, rec.Body.String())
	}
	revoked := wsA.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "session_revoked" })
	if revoked["reason"] != "kicked" {
		t.Fatalf("revoked event = %v", revoked)
	}
	// wait for server to close A's connection
	_ = wsA.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := wsA.conn.ReadMessage(); err == nil {
		t.Fatalf("expected A's websocket to close after kick")
	}
	// old device cookie is rejected as kicked
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusForbidden || jsonMap(t, rec)["error"] != "kicked" {
		t.Fatalf("kicked me = %d %s", rec.Code, rec.Body.String())
	}
	// recovery token is also invalid after kick
	payload, _ := json.Marshal(map[string]string{"device_id": a.DeviceID, "recovery_token": a.RecoveryToken})
	rec = e.req(http.MethodPost, e.lanURL("/api/device/recover"), testRemoteA, nil, payload, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden || jsonMap(t, rec)["error"] != "kicked" {
		t.Fatalf("kicked recover = %d %s", rec.Code, rec.Body.String())
	}
	// kicked device cannot init uploads
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads"), testRemoteA, []*http.Cookie{a.Cookie}, initBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("kicked upload init = %d, want 403", rec.Code)
	}
	// kicked device no longer listed to host
	rec = e.adminReq(http.MethodGet, "/api/admin/devices", admin, nil)
	devs = jsonMap(t, rec)["devices"].([]any)
	if len(devs) != 1 || devs[0].(map[string]any)["id"] != b.DeviceID {
		t.Fatalf("devices after kick = %v", devs)
	}
	// no ban API anywhere: old path must 404
	rec = e.adminReq(http.MethodPost, "/api/admin/devices/"+a.DeviceID+"/ban", admin, nil)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unexpected ban endpoint status = %d", rec.Code)
	}
	// kicked user can rejoin as a brand-new device through the same still-valid invite (no ban by design)
	_, a2 := e.joinWithInvite(e.invite, "小明回来了", testRemoteA)
	if a2 == nil || a2.DeviceID == a.DeviceID {
		t.Fatalf("expected a new device identity after rejoin")
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteA, []*http.Cookie{a2.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || jsonMap(t, rec)["me"].(map[string]any)["muted"] != false {
		t.Fatalf("new device should start fresh and unmuted: %d %s", rec.Code, rec.Body.String())
	}
}

// helpers for uploads

func (e *testEnv) uploadInit(cookie *http.Cookie, remote, name string, size int64, mime, kind string, thumbSize int64) *httptest.ResponseRecorder {
	payload, _ := json.Marshal(map[string]any{"name": name, "size": size, "mime": mime, "kind": kind, "thumb_size": thumbSize})
	return e.req(http.MethodPost, e.lanURL("/api/uploads"), remote, []*http.Cookie{cookie}, payload, map[string]string{"Content-Type": "application/json"})
}

func (e *testEnv) uploadChunk(cookie *http.Cookie, remote, uploadID string, idx int, data []byte) *httptest.ResponseRecorder {
	return e.req(http.MethodPut, e.lanURL(fmt.Sprintf("/api/uploads/%s/chunks/%d", uploadID, idx)), remote, []*http.Cookie{cookie}, data, map[string]string{"Content-Type": "application/octet-stream"})
}

func (e *testEnv) uploadSimple(cookie *http.Cookie, remote, name string, data []byte, mime, kind string) (*httptest.ResponseRecorder, map[string]any) {
	e.t.Helper()
	rec := e.uploadInit(cookie, remote, name, int64(len(data)), mime, kind, 0)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("upload init: %d %s", rec.Code, rec.Body.String())
	}
	init := jsonMap(e.t, rec)
	id := init["upload_id"].(string)
	total := int(init["total_chunks"].(float64))
	cs := int(init["chunk_size"].(float64))
	for i := 0; i < total; i++ {
		start := i * cs
		end := start + cs
		if end > len(data) {
			end = len(data)
		}
		rec = e.uploadChunk(cookie, remote, id, i, data[start:end])
		if rec.Code != http.StatusOK {
			e.t.Fatalf("chunk %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+id+"/complete"), remote, []*http.Cookie{cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("complete: %d %s", rec.Code, rec.Body.String())
	}
	return rec, jsonMap(e.t, rec)
}

func TestUploadFlowLargeFileAndRange(t *testing.T) {
	e := newTestEnv(t)
	admin := e.hostCookie()
	// allow 40MB files/storage for multi-chunk tests
	e.setSettings(admin, 604800, 40<<20, 100<<20)
	a := e.join("上传者", testRemoteA)
	b := e.join("旁观者", testRemoteB)

	// Build deterministic 20MB + 123 bytes (3 chunks with 8MiB chunk size).
	size := 20<<20 + 123
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*31 + 7) & 0xff)
	}
	rec := e.uploadInit(a.Cookie, testRemoteA, "大文件 测试.bin", int64(size), "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d %s", rec.Code, rec.Body.String())
	}
	init := jsonMap(t, rec)
	uploadID := init["upload_id"].(string)
	if int(init["total_chunks"].(float64)) != 3 || int(init["chunk_size"].(float64)) != ChunkSize {
		t.Fatalf("unexpected init: %v", init)
	}

	// Another device cannot access this upload.
	rec = e.uploadChunk(b.Cookie, testRemoteB, uploadID, 0, data[:ChunkSize])
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other user's chunk = %d, want 403", rec.Code)
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/uploads/"+uploadID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other user's status = %d, want 403", rec.Code)
	}
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+uploadID+"/complete"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other user's complete = %d, want 403", rec.Code)
	}

	// Wrong chunk length is rejected without marking the chunk.
	rec = e.uploadChunk(a.Cookie, testRemoteA, uploadID, 0, data[:100])
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short chunk = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	// Complete before all chunks => 409.
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+uploadID+"/complete"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusConflict || jsonMap(t, rec)["error"] != "upload_incomplete" {
		t.Fatalf("premature complete = %d %s", rec.Code, rec.Body.String())
	}

	// Upload out of order: chunk 2, chunk 0, then check bitmap, then chunk 1.
	chunks := [][]byte{data[:ChunkSize], data[ChunkSize : 2*ChunkSize], data[2*ChunkSize:]}
	for _, idx := range []int{2, 0} {
		rec = e.uploadChunk(a.Cookie, testRemoteA, uploadID, idx, chunks[idx])
		if rec.Code != http.StatusOK {
			t.Fatalf("chunk %d = %d %s", idx, rec.Code, rec.Body.String())
		}
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/uploads/"+uploadID), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	st := jsonMap(t, rec)
	if len(st["received"].([]any)) != 2 {
		t.Fatalf("status after 2 chunks: %v", st)
	}
	// Simulated connection drop: resume by uploading only missing chunk 1.
	rec = e.uploadChunk(a.Cookie, testRemoteA, uploadID, 1, chunks[1])
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk 1 = %d %s", rec.Code, rec.Body.String())
	}
	// Out-of-range chunk.
	rec = e.uploadChunk(a.Cookie, testRemoteA, uploadID, 3, []byte("x"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("out of range chunk = %d, want 400", rec.Code)
	}

	// Complete and inspect message/file.
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+uploadID+"/complete"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	cm := jsonMap(t, rec)
	msg := cm["message"].(map[string]any)
	file := msg["file"].(map[string]any)
	if msg["kind"] != "file" || file["name"] != "大文件 测试.bin" || int64(file["size"].(float64)) != int64(size) || file["deleted"] != false {
		t.Fatalf("unexpected file message: %v", msg)
	}
	fileID := file["id"].(string)
	if file["has_thumb"] != false || file["mime"] != "application/octet-stream" {
		t.Fatalf("unexpected file metadata: %v", file)
	}

	// Full download matches SHA-256; Chinese filename in Content-Disposition.
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download = %d", rec.Code)
	}
	got := rec.Body.Bytes()
	sum1 := sha256.Sum256(data)
	sum2 := sha256.Sum256(got)
	if len(got) != size || sum1 != sum2 {
		t.Fatalf("downloaded bytes mismatch: len=%d want=%d", len(got), size)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("download content-type = %q", ct)
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, "filename") {
		t.Fatalf("content-disposition = %q", cd)
	}
	if rec.Header().Get("Content-Security-Policy") != fileCSP {
		t.Fatalf("file CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
	// Inline is never allowed for non-image files.
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID+"?inline=1"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("non-image inline request must stay attachment: %q", rec.Header().Get("Content-Disposition"))
	}

	// Range download.
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, map[string]string{"Range": "bytes=1048570-1048589"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), data[1048570:1048590]) {
		t.Fatalf("range body mismatch")
	}
	if cr := rec.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 1048570-1048589/") {
		t.Fatalf("Content-Range = %q", cr)
	}
	// HEAD support via ServeContent.
	rec = e.req(http.MethodHead, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD download: code=%d len=%d accept-ranges=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Accept-Ranges"))
	}

	// Access without session is denied.
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID), testRemoteA, nil, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("download without cookie = %d, want 401", rec.Code)
	}
	// Another device cannot delete the uploader's file.
	rec = e.req(http.MethodDelete, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner delete = %d, want 403", rec.Code)
	}
	// Stored temp file is gone; tmp dir is empty; completion twice -> 404.
	entries, _ := os.ReadDir(filepath.Join(e.dataDir, "tmp"))
	if len(entries) != 0 {
		t.Fatalf("tmp dir not empty after complete: %v", entries)
	}
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+uploadID+"/complete"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("complete after done = %d, want 404", rec.Code)
	}
	// File is listed for admin and used bytes accounted.
	rec = e.adminReq(http.MethodGet, "/api/admin/files", admin, nil)
	af := jsonMap(t, rec)
	if len(af["files"].([]any)) != 1 || int64(af["used_bytes"].(float64)) != int64(size) {
		t.Fatalf("admin files = %v", af)
	}
	// Storage shows zero reserved after completion and no leftover tmp.
	ov := jsonMap(t, e.adminReq(http.MethodGet, "/api/admin/overview", admin, nil))
	if ov["stats"].(map[string]any)["reserved_bytes"].(float64) != 0 {
		t.Fatalf("reserved bytes not released: %v", ov["stats"])
	}
}

func TestImageUploadsThumbnailsAndDowngrade(t *testing.T) {
	e := newTestEnv(t)
	admin := e.hostCookie()
	a := e.join("图片", testRemoteA)
	b := e.join("下载者", testRemoteB)

	// Tiny PNG-magic payload (server sniffs headers, never decodes).
	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 'I', 'H', 'D', 'R'}, []byte("fake-png-body-for-tests-0123456789")...)
	jpegThumb := append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}, []byte("jfif-thumbnail-test")...)

	rec := e.uploadInit(a.Cookie, testRemoteA, "截图 1.png", int64(len(png)), "image/png", "image", int64(len(jpegThumb)))
	if rec.Code != http.StatusOK {
		t.Fatalf("image init = %d %s", rec.Code, rec.Body.String())
	}
	init := jsonMap(t, rec)
	upID := init["upload_id"].(string)
	// Invalid thumbnail magic is rejected.
	rec = e.req(http.MethodPut, e.lanURL("/api/uploads/"+upID+"/thumb"), testRemoteA, []*http.Cookie{a.Cookie}, []byte("<svg>evil</svg>0123"), map[string]string{"Content-Type": "image/jpeg"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad thumb = %d, want 400", rec.Code)
	}
	// Valid JPEG-magic thumbnail.
	rec = e.req(http.MethodPut, e.lanURL("/api/uploads/"+upID+"/thumb"), testRemoteA, []*http.Cookie{a.Cookie}, jpegThumb, map[string]string{"Content-Type": "image/jpeg"})
	if rec.Code != http.StatusOK {
		t.Fatalf("thumb upload = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.uploadChunk(a.Cookie, testRemoteA, upID, 0, png)
	if rec.Code != http.StatusOK {
		t.Fatalf("png chunk = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+upID+"/complete"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("image complete = %d %s", rec.Code, rec.Body.String())
	}
	msg := jsonMap(t, rec)["message"].(map[string]any)
	file := msg["file"].(map[string]any)
	fileID := file["id"].(string)
	if msg["kind"] != "image" || file["kind"] != "image" || file["mime"] != "image/png" || file["has_thumb"] != true || file["name"] != "截图 1.png" {
		t.Fatalf("unexpected image metadata: %v", msg)
	}
	// Thumbnail endpoint.
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID+"/thumb"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), jpegThumb) || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumb download: %d ct=%q len=%d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	// Original inline works only for verified raster images.
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID+"?inline=1"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("inline image: code=%d ct=%q cd=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("non-inline original should be attachment: ct=%q cd=%q", rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
	}

	// SVG / HTML disguised as image must be downgraded to a plain file, never inline.
	for _, tc := range []struct {
		name string
		mime string
		data string
	}{
		{"evil.svg", "image/svg+xml", "<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>"},
		{"evil.png", "image/png", "<html><script>alert(1)</script></html>"},
	} {
		rec = e.uploadInit(a.Cookie, testRemoteA, tc.name, int64(len(tc.data)), tc.mime, "image", 0)
		if rec.Code != http.StatusOK {
			t.Fatalf("disguised init %s = %d %s", tc.name, rec.Code, rec.Body.String())
		}
		uid := jsonMap(t, rec)["upload_id"].(string)
		rec = e.uploadChunk(a.Cookie, testRemoteA, uid, 0, []byte(tc.data))
		if rec.Code != http.StatusOK {
			t.Fatalf("disguised chunk: %d", rec.Code)
		}
		rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+uid+"/complete"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("disguised complete: %d %s", rec.Code, rec.Body.String())
		}
		m := jsonMap(t, rec)["message"].(map[string]any)
		f := m["file"].(map[string]any)
		if m["kind"] != "file" || f["kind"] != "file" || f["mime"] != "application/octet-stream" || f["has_thumb"] != false {
			t.Fatalf("disguised image was not downgraded (%s): %v", tc.name, m)
		}
		rec = e.req(http.MethodGet, e.lanURL("/api/files/"+f["id"].(string)+"?inline=1"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
		if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") || rec.Header().Get("Content-Security-Policy") != fileCSP {
			t.Fatalf("unsafe file served inline: cd=%q csp=%q", rec.Header().Get("Content-Disposition"), rec.Header().Get("Content-Security-Policy"))
		}
	}

	// Owner deletes the image via common file endpoint: messages are updated, file 410, disk removed.
	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()
	wsB := wsDial(e, ts.URL, cookieDevice, b.Cookie.Value)
	wsB.sync()
	rec = e.req(http.MethodDelete, e.lanURL("/api/files/"+fileID), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete file = %d %s", rec.Code, rec.Body.String())
	}
	upd := wsB.waitFor(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "message_updated" {
			return false
		}
		m, _ := ev["message"].(map[string]any)
		if m == nil {
			return false
		}
		f, _ := m["file"].(map[string]any)
		return f != nil && f["id"] == fileID
	})
	if upd["message"].(map[string]any)["file"].(map[string]any)["deleted"] != true {
		t.Fatalf("deleted file message update wrong: %v", upd)
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("download deleted file = %d, want 410", rec.Code)
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID+"/thumb"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("thumb of deleted file = %d, want 404", rec.Code)
	}
	rec = e.adminReq(http.MethodGet, "/api/admin/files", admin, nil)
	for _, item := range jsonMap(t, rec)["files"].([]any) {
		if item.(map[string]any)["id"] == fileID {
			t.Fatalf("admin files should exclude deleted file %s", fileID)
		}
	}
	// Zero-byte files are rejected for image type but accepted as plain files.
	rec, zmsg := e.uploadSimple(a.Cookie, testRemoteA, "empty.txt", nil, "text/plain", "file")
	if rec.Code != http.StatusOK {
		t.Fatalf("zero byte upload = %d %s", rec.Code, rec.Body.String())
	}
	zf := zmsg["message"].(map[string]any)["file"].(map[string]any)
	if zf["size"].(float64) != 0 || zf["deleted"] != false {
		t.Fatalf("zero byte file metadata: %v", zf)
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+zf["id"].(string)), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("zero byte download: %d len=%d", rec.Code, rec.Body.Len())
	}
}

func TestQuotaLimitsAndConcurrentReservation(t *testing.T) {
	e := newTestEnv(t)
	admin := e.hostCookie()
	a := e.join("A", testRemoteA)
	b := e.join("B", testRemoteB)
	const mb = int64(1 << 20)
	// max single 8MiB, total 12MiB
	e.setSettings(admin, 604800, 8*mb, 12*mb)

	// Single file over limit -> 413.
	rec := e.uploadInit(a.Cookie, testRemoteA, "too-big.bin", 9*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusRequestEntityTooLarge || jsonMap(t, rec)["error"] != "file_too_large" {
		t.Fatalf("too large = %d %s", rec.Code, rec.Body.String())
	}
	// First reservation 8MiB.
	rec = e.uploadInit(a.Cookie, testRemoteA, "eight.bin", 8*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("init eight = %d %s", rec.Code, rec.Body.String())
	}
	firstID := jsonMap(t, rec)["upload_id"].(string)
	// Second 5MiB would exceed 12MiB with 8MiB reserved -> 507.
	rec = e.uploadInit(b.Cookie, testRemoteB, "five.bin", 5*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusInsufficientStorage || jsonMap(t, rec)["error"] != "quota_exceeded" {
		t.Fatalf("quota exceeded = %d %s", rec.Code, rec.Body.String())
	}
	// Overview reports reserved bytes.
	ov := jsonMap(t, e.adminReq(http.MethodGet, "/api/admin/overview", admin, nil))
	if int64(ov["stats"].(map[string]any)["reserved_bytes"].(float64)) != 8*mb {
		t.Fatalf("reserved_bytes = %v", ov["stats"])
	}
	// Cancelling the reservation frees it and removes the temp file.
	rec = e.req(http.MethodDelete, e.lanURL("/api/uploads/"+firstID), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d", rec.Code)
	}
	entries, _ := os.ReadDir(filepath.Join(e.dataDir, "tmp"))
	if len(entries) != 0 {
		t.Fatalf("tmp not cleaned after cancel: %v", entries)
	}
	// Now 8MiB from B fits.
	data := bytes.Repeat([]byte("x"), int(8*mb))
	rec = e.uploadInit(b.Cookie, testRemoteB, "eight-b.bin", 8*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("init after cancel = %d %s", rec.Code, rec.Body.String())
	}
	up := jsonMap(t, rec)
	upID := up["upload_id"].(string)
	rec = e.uploadChunk(b.Cookie, testRemoteB, upID, 0, data)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload big chunk = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.req(http.MethodPost, e.lanURL("/api/uploads/"+upID+"/complete"), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	fileID := jsonMap(t, rec)["message"].(map[string]any)["file"].(map[string]any)["id"].(string)
	// 8MiB used, 4MiB remaining: 5MiB rejected, 4MiB accepted.
	rec = e.uploadInit(a.Cookie, testRemoteA, "five.bin", 5*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("quota after complete = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.uploadInit(a.Cookie, testRemoteA, "four.bin", 4*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("4MiB should fit: %d %s", rec.Code, rec.Body.String())
	}
	fourID := jsonMap(t, rec)["upload_id"].(string)
	_ = e.req(http.MethodDelete, e.lanURL("/api/uploads/"+fourID), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)

	// Delete the completed file by owner -> quota is available again.
	rec = e.req(http.MethodDelete, e.lanURL("/api/files/"+fileID), testRemoteB, []*http.Cookie{b.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete file = %d", rec.Code)
	}
	rec = e.uploadInit(a.Cookie, testRemoteA, "five-again.bin", 5*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("quota not released after delete: %d %s", rec.Code, rec.Body.String())
	}
	// Kick B mid-upload should cancel B's active upload session.
	rec = e.uploadInit(b.Cookie, testRemoteB, "b-inflight.bin", 3*mb, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("B init for kick test: %d %s", rec.Code, rec.Body.String())
	}
	bUp := jsonMap(t, rec)["upload_id"].(string)
	rec = e.adminReq(http.MethodPost, "/api/admin/devices/"+b.DeviceID+"/kick", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("kick B = %d", rec.Code)
	}
	// B's in-flight upload is gone and its temp file removed.
	if sess := e.srv.uploads.find(bUp); sess != nil {
		t.Fatalf("upload session survived kick")
	}
}

func TestExpiryCleanupAndSettings(t *testing.T) {
	e := newTestEnv(t)
	admin := e.hostCookie()
	a := e.join("A", testRemoteA)
	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()
	wsA := wsDial(e, ts.URL, cookieDevice, a.Cookie.Value)
	wsA.sync()

	// Invalid settings rejected.
	for _, body := range []string{
		`{"room_name":"","file_ttl_seconds":3600,"max_file_size":1048576,"total_storage":2097152}`,
		`{"room_name":"x","file_ttl_seconds":-1,"max_file_size":1048576,"total_storage":2097152}`,
		`{"room_name":"x","file_ttl_seconds":3600,"max_file_size":1048576,"total_storage":524288}`,
		`{"room_name":"x","file_ttl_seconds":3600,"max_file_size":0,"total_storage":2097152}`,
	} {
		rec := e.adminReq(http.MethodPut, "/api/admin/settings", admin, []byte(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings accepted (%d): %s", rec.Code, body)
		}
	}

	// Valid settings broadcast room_updated.
	payload, _ := json.Marshal(map[string]any{
		"room_name": "新房间名", "file_ttl_seconds": 1, "max_file_size": 4 << 20, "total_storage": 20 << 20,
	})
	rec := e.adminReq(http.MethodPut, "/api/admin/settings", admin, payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings update = %d %s", rec.Code, rec.Body.String())
	}
	re := wsA.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "room_updated" })
	room := re["room"].(map[string]any)
	if room["name"] != "新房间名" || int64(room["file_ttl_seconds"].(float64)) != 1 || int64(room["max_file_size"].(float64)) != 4<<20 {
		t.Fatalf("room_updated payload = %v", room)
	}

	// Upload a file with TTL=1s.
	_, cm := e.uploadSimple(a.Cookie, testRemoteA, "expire.txt", []byte("will expire"), "text/plain", "file")
	msg := cm["message"].(map[string]any)
	file := msg["file"].(map[string]any)
	fileID := file["id"].(string)
	exp := int64(file["expires_at"].(float64))
	if exp <= nowMs() || exp > nowMs()+3000 {
		t.Fatalf("unexpected expires_at: %d", exp)
	}
	// Wait past expiry; before cleanup ticker fires, download must already be refused.
	time.Sleep(1100 * time.Millisecond)
	rec = e.req(http.MethodGet, e.lanURL("/api/files/"+fileID), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("expired download = %d, want 410 (body %s)", rec.Code, rec.Body.String())
	}
	// Run cleanup synchronously -> message update broadcast + disk removed + quota freed.
	e.srv.runCleanup()
	upd := wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "message_updated" {
			return false
		}
		m, _ := ev["message"].(map[string]any)
		if m == nil {
			return false
		}
		f, _ := m["file"].(map[string]any)
		return f != nil && f["id"] == fileID && f["deleted"] == true
	})
	updFile := upd["message"].(map[string]any)["file"].(map[string]any)
	if updFile["deleted"] != true {
		t.Fatalf("expired file not marked deleted: %v", upd)
	}
	if _, err := os.Stat(filepath.Join(e.dataDir, "files", fileID)); !os.IsNotExist(err) {
		t.Fatalf("expired file still on disk: %v", err)
	}
	ov := jsonMap(t, e.adminReq(http.MethodGet, "/api/admin/overview", admin, nil))
	if ov["stats"].(map[string]any)["files"].(float64) != 0 || ov["stats"].(map[string]any)["files_bytes"].(float64) != 0 {
		t.Fatalf("expired file still counted: %v", ov["stats"])
	}

	// Invite rotation: old code fails for new joins, existing device still works, new code works.
	rec = e.adminReq(http.MethodPost, "/api/admin/invite/rotate", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate = %d", rec.Code)
	}
	newInvite := jsonMap(t, rec)["invite_code"].(string)
	if newInvite == e.invite || newInvite == "" {
		t.Fatalf("invite not rotated")
	}
	rec, _ = e.joinWithInvite(e.invite, "旧码", testRemoteB)
	if rec.Code != http.StatusForbidden || jsonMap(t, rec)["error"] != "invalid_invite" {
		t.Fatalf("old invite still works: %d %s", rec.Code, rec.Body.String())
	}
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("existing device broken by invite rotation: %d", rec.Code)
	}
	rec, b := e.joinWithInvite(newInvite, "新码", testRemoteB)
	if rec.Code != http.StatusOK || b == nil {
		t.Fatalf("new invite join failed: %d %s", rec.Code, rec.Body.String())
	}

	// Clear messages first: chat_cleared broadcast, files remain.
	e.setSettings(admin, 604800, 4<<20, 20<<20)
	_, cm2 := e.uploadSimple(a.Cookie, testRemoteA, "keep.txt", []byte("file survives clear"), "text/plain", "file")
	keptID := cm2["message"].(map[string]any)["file"].(map[string]any)["id"].(string)
	rec = e.adminReq(http.MethodPost, "/api/admin/clear/messages", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear messages = %d", rec.Code)
	}
	_ = wsA.waitFor(3*time.Second, func(ev map[string]any) bool { return ev["type"] == "chat_cleared" })
	rec = e.req(http.MethodGet, e.lanURL("/api/messages"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if got := len(jsonMap(t, rec)["messages"].([]any)); got != 0 {
		t.Fatalf("messages remain after clear: %d", got)
	}
	rec = e.adminReq(http.MethodGet, "/api/admin/files", admin, nil)
	if len(jsonMap(t, rec)["files"].([]any)) != 1 {
		t.Fatalf("files should survive clear messages")
	}
	// Clear files: file gone from disk, files list empty, quota free.
	rec = e.adminReq(http.MethodPost, "/api/admin/clear/files", admin, nil)
	if rec.Code != http.StatusOK || jsonMap(t, rec)["count"].(float64) != 1 {
		t.Fatalf("clear files = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(e.dataDir, "files", keptID)); !os.IsNotExist(err) {
		t.Fatalf("cleared file still on disk")
	}
	ov = jsonMap(t, e.adminReq(http.MethodGet, "/api/admin/overview", admin, nil))
	if ov["stats"].(map[string]any)["files"].(float64) != 0 {
		t.Fatalf("files remain after clear: %v", ov["stats"])
	}
}

func TestRestartPersistenceDeviceAndHostAuth(t *testing.T) {
	dir := t.TempDir()
	launch1 := "launch-before-restart"
	srv1, err := NewServer(Config{Port: 8787, DataDir: dir, LaunchToken: launch1})
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	env1 := &testEnv{t: t, srv: srv1, dataDir: dir, launch: launch1}
	rs1, _ := srv1.store.GetSettings()
	env1.invite, env1.adminKey = rs1.InviteCode, rs1.AdminKey
	admin1 := env1.hostCookie()
	a := env1.join("重启测试", testRemoteA)

	// Host sends a text message over WS.
	hdr := http.Header{}
	hdr.Set("Cookie", cookieAdmin+"="+admin1.Value)
	ts1 := httptest.NewServer(srv1.Handler())
	wsURL := "ws" + strings.TrimPrefix(ts1.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("ws dial host: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "send", "client_msg_id": "persist-1", "text": "重启前的房主消息"}); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	// Wait for the broadcast so we know it was persisted.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	gotPersist := false
	for i := 0; i < 10 && !gotPersist; i++ {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var ev map[string]any
		_ = json.Unmarshal(data, &ev)
		if ev["type"] == "message" {
			m, _ := ev["message"].(map[string]any)
			gotPersist = m != nil && m["text"] == "重启前的房主消息"
		}
	}
	if !gotPersist {
		t.Fatalf("host message broadcast not observed")
	}
	_ = conn.Close()
	ts1.Close()

	// Host uploads a small file via loopback HTTP.
	fileData := []byte("persisted file content 重启后仍可下载")
	initRec := env1.req(http.MethodPost, "http://127.0.0.1:8787/api/uploads", testLoopback, []*http.Cookie{admin1}, []byte(`{"name":"persist.txt","size":`+fmt.Sprint(len(fileData))+`,"mime":"text/plain","kind":"file","thumb_size":0}`), map[string]string{"Content-Type": "application/json"})
	if initRec.Code != http.StatusOK {
		t.Fatalf("host upload init: %d %s", initRec.Code, initRec.Body.String())
	}
	upID := jsonMap(t, initRec)["upload_id"].(string)
	chunkRec := env1.req(http.MethodPut, "http://127.0.0.1:8787/api/uploads/"+upID+"/chunks/0", testLoopback, []*http.Cookie{admin1}, fileData, map[string]string{"Content-Type": "application/octet-stream"})
	if chunkRec.Code != http.StatusOK {
		t.Fatalf("host chunk: %d %s", chunkRec.Code, chunkRec.Body.String())
	}
	completeRec := env1.req(http.MethodPost, "http://127.0.0.1:8787/api/uploads/"+upID+"/complete", testLoopback, []*http.Cookie{admin1}, nil, nil)
	if completeRec.Code != http.StatusOK {
		t.Fatalf("host complete: %d %s", completeRec.Code, completeRec.Body.String())
	}
	hostFileMsg := jsonMap(t, completeRec)["message"].(map[string]any)
	if hostFileMsg["sender_type"] != "host" || hostFileMsg["file"].(map[string]any)["name"] != "persist.txt" {
		t.Fatalf("host upload message unexpected: %v", hostFileMsg)
	}
	fileID := hostFileMsg["file"].(map[string]any)["id"].(string)

	annRec := env1.adminReq(http.MethodPut, "/api/admin/announcement", admin1, []byte(`{"text":"重启后仍在的公告"}`))
	if annRec.Code != http.StatusOK {
		t.Fatalf("set announcement before restart: %d %s", annRec.Code, annRec.Body.String())
	}

	// Leave a stale temp file to be cleaned on next startup.
	_ = os.WriteFile(filepath.Join(dir, "tmp", "stale.part"), []byte("junk"), 0o600)

	srv1.Close()

	srv2, err := NewServer(Config{Port: 8787, DataDir: dir, LaunchToken: "launch-after-restart"})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	t.Cleanup(func() { srv2.Close() })
	env2 := &testEnv{t: t, srv: srv2, dataDir: dir, launch: "launch-after-restart", invite: env1.invite, adminKey: env1.adminKey}

	// tmp leftover removed on startup
	if ents, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(ents) != 0 {
		t.Fatalf("stale tmp not cleaned on restart: %v", ents)
	}
	// Same device cookie works after restart.
	rec := env2.req(http.MethodGet, env2.lanURL("/api/me"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || jsonMap(t, rec)["me"].(map[string]any)["id"] != a.DeviceID {
		t.Fatalf("device cookie after restart: %d %s", rec.Code, rec.Body.String())
	}
	// Messages and file survive, ordered.
	rec = env2.req(http.MethodGet, env2.lanURL("/api/messages"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("messages after restart: %d", rec.Code)
	}
	msgs := jsonMap(t, rec)["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 persisted messages, got %d: %v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["text"] != "重启前的房主消息" || msgs[1].(map[string]any)["kind"] != "file" {
		t.Fatalf("persisted messages unexpected: %v", msgs)
	}
	rec = env2.req(http.MethodGet, env2.lanURL("/api/files/"+fileID), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), fileData) {
		t.Fatalf("file after restart: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// Host admin cookie issued before restart remains valid (admin key persisted).
	rec = env2.adminReq(http.MethodGet, "/api/admin/overview", admin1, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("host cookie after restart = %d %s", rec.Code, rec.Body.String())
	}
	ov := jsonMap(t, rec)
	if ov["invite_code"] != env1.invite || ov["stats"].(map[string]any)["files"].(float64) != 1 {
		t.Fatalf("overview after restart unexpected: %v", ov)
	}
	if got := ov["room"].(map[string]any)["announcement"]; got != "重启后仍在的公告" {
		t.Fatalf("announcement lost after restart: %v", got)
	}
	// Old launch token from the previous process must not work for host login.
	rec = env2.req(http.MethodGet, "http://127.0.0.1:8787/auth/host?k="+launch1, testLoopback, nil, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("old launch token accepted after restart: %d", rec.Code)
	}
	// New launch token works.
	rec = env2.req(http.MethodGet, "http://127.0.0.1:8787/auth/host?k=launch-after-restart", testLoopback, nil, nil, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("new launch token failed after restart: %d", rec.Code)
	}
}

func TestAnnouncement(t *testing.T) {
	e := newTestEnv(t)
	admin := e.hostCookie()
	a := e.join("A", testRemoteA)
	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()
	wsA := wsDial(e, ts.URL, cookieDevice, a.Cookie.Value)
	syncA := wsA.sync()
	if got := syncA["room"].(map[string]any)["announcement"]; got != "" {
		t.Fatalf("fresh announcement = %v, want empty string", got)
	}

	// Guests cannot set the announcement (admin-only endpoint), even from loopback.
	payload, _ := json.Marshal(map[string]string{"text": "guest was here"})
	rec := e.req(http.MethodPut, e.lanURL("/api/admin/announcement"), testRemoteA, []*http.Cookie{a.Cookie}, payload, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest setting announcement = %d, want 403", rec.Code)
	}

	// Overlong announcement is rejected by rune count.
	long := strings.Repeat("公", MaxAnnouncementRunes+1)
	payload, _ = json.Marshal(map[string]string{"text": long})
	rec = e.adminReq(http.MethodPut, "/api/admin/announcement", admin, payload)
	if rec.Code != http.StatusBadRequest || jsonMap(t, rec)["error"] != "announcement_too_long" {
		t.Fatalf("overlong announcement = %d %s", rec.Code, rec.Body.String())
	}

	// Normalize CRLF to LF, trim outer whitespace, keep interior spacing/emoji/URL.
	want := "📌 今晚 8 点开会\n链接：https://example.com/x  \n第三行"
	payload, _ = json.Marshal(map[string]string{"text": "  📌 今晚 8 点开会\r\n链接：https://example.com/x  \r\n第三行  "})
	rec = e.adminReq(http.MethodPut, "/api/admin/announcement", admin, payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("set announcement = %d %s", rec.Code, rec.Body.String())
	}
	room := jsonMap(t, rec)["room"].(map[string]any)
	if room["announcement"] != want {
		t.Fatalf("announcement = %q, want %q", room["announcement"], want)
	}
	// Connected guest receives the room_updated broadcast.
	ev := wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "room_updated" {
			return false
		}
		rm, _ := ev["room"].(map[string]any)
		return rm != nil && rm["announcement"] == want
	})
	if ev["room"].(map[string]any)["name"] != "LanRoom 房间" {
		t.Fatalf("room_updated lost other room fields: %v", ev["room"])
	}
	// Existing guest /api/me reflects it.
	rec = e.req(http.MethodGet, e.lanURL("/api/me"), testRemoteA, []*http.Cookie{a.Cookie}, nil, nil)
	if got := jsonMap(t, rec)["room"].(map[string]any)["announcement"]; got != want {
		t.Fatalf("/api/me announcement = %v", got)
	}
	// A newly joined device sees the announcement immediately in join response and WS sync.
	rec, b := e.joinWithInvite(e.invite, "B", testRemoteB)
	if rec.Code != http.StatusOK || b == nil {
		t.Fatalf("join B = %d %s", rec.Code, rec.Body.String())
	}
	if got := jsonMap(t, rec)["room"].(map[string]any)["announcement"]; got != want {
		t.Fatalf("join response announcement = %v", got)
	}
	wsB := wsDial(e, ts.URL, cookieDevice, b.Cookie.Value)
	syncB := wsB.sync()
	if got := syncB["room"].(map[string]any)["announcement"]; got != want {
		t.Fatalf("sync B announcement = %v", got)
	}

	// Saving room settings (name/TTL/limits) must not wipe the announcement.
	e.setSettings(admin, 3600, 4<<20, 16<<20)
	ov := jsonMap(t, e.adminReq(http.MethodGet, "/api/admin/overview", admin, nil))
	if got := ov["room"].(map[string]any)["announcement"]; got != want {
		t.Fatalf("announcement lost after settings update: %v", got)
	}
	// Wait for A's settings room_updated before testing the clear event.
	_ = wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "room_updated" {
			return false
		}
		rm, _ := ev["room"].(map[string]any)
		return rm != nil && rm["name"] == "测试房间"
	})

	// Exactly 500 runes is allowed.
	exact := strings.Repeat("字", MaxAnnouncementRunes)
	payload, _ = json.Marshal(map[string]string{"text": exact})
	rec = e.adminReq(http.MethodPut, "/api/admin/announcement", admin, payload)
	if rec.Code != http.StatusOK || jsonMap(t, rec)["room"].(map[string]any)["announcement"] != exact {
		t.Fatalf("exact-limit announcement = %d %s", rec.Code, rec.Body.String())
	}
	// Drain the exact update on A, then clear using whitespace-only input.
	_ = wsA.waitFor(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "room_updated" {
			return false
		}
		rm, _ := ev["room"].(map[string]any)
		return rm != nil && rm["announcement"] == exact
	})
	rec = e.adminReq(http.MethodPut, "/api/admin/announcement", admin, []byte(`{"text":" \r\n\t "}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear announcement = %d %s", rec.Code, rec.Body.String())
	}
	if got := jsonMap(t, rec)["room"].(map[string]any)["announcement"]; got != "" {
		t.Fatalf("cleared announcement = %v, want empty", got)
	}
	for _, c := range []*wsTestClient{wsA, wsB} {
		_ = c.waitFor(3*time.Second, func(ev map[string]any) bool {
			if ev["type"] != "room_updated" {
				return false
			}
			rm, _ := ev["room"].(map[string]any)
			ann, ok := rm["announcement"].(string)
			return ok && ann == ""
		})
	}
	// Unauthenticated call rejected.
	rec = e.req(http.MethodPut, "http://127.0.0.1:8787/api/admin/announcement", testLoopback, nil, []byte(`{"text":"x"}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated announcement = %d, want 403", rec.Code)
	}
}

func TestStaleUploadCleanupAndJSONLimits(t *testing.T) {
	e := newTestEnv(t)
	admin := e.hostCookie()
	a := e.join("A", testRemoteA)
	// Reserve an upload and mark it stale.
	rec := e.uploadInit(a.Cookie, testRemoteA, "stale.bin", 1<<20, "application/octet-stream", "file", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("init stale = %d", rec.Code)
	}
	upID := jsonMap(t, rec)["upload_id"].(string)
	sess := e.srv.uploads.find(upID)
	sess.mu.Lock()
	sess.UpdatedAt = nowMs() - UploadSessionTTL.Milliseconds() - 1000
	sess.mu.Unlock()
	e.srv.uploads.CleanupStale(nowMs())
	if e.srv.uploads.find(upID) != nil {
		t.Fatalf("stale upload not cleaned")
	}
	entries, _ := os.ReadDir(filepath.Join(e.dataDir, "tmp"))
	if len(entries) != 0 {
		t.Fatalf("stale tmp files left: %v", entries)
	}
	rec = e.uploadChunk(a.Cookie, testRemoteA, upID, 0, []byte("x"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("chunk on cleaned upload = %d, want 404", rec.Code)
	}
	// Malformed JSON requests fail cleanly.
	rec = e.req(http.MethodPost, e.lanURL("/api/join"), testRemoteA, nil, []byte("{not json"), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed join = %d, want 400", rec.Code)
	}
	// Artificially invoke cleanup on fresh server: tmp dirs are wiped on startup.
	dir2 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir2, "tmp"), 0o755)
	_ = os.WriteFile(filepath.Join(dir2, "tmp", "leftover.part"), []byte("abc"), 0o600)
	srv2, err := NewServer(Config{Port: 8788, DataDir: dir2, LaunchToken: "x"})
	if err != nil {
		t.Fatalf("NewServer2: %v", err)
	}
	defer srv2.Close()
	ents, _ := os.ReadDir(filepath.Join(dir2, "tmp"))
	if len(ents) != 0 {
		t.Fatalf("tmp leftover not cleaned on startup: %v", ents)
	}
	_ = admin
}
