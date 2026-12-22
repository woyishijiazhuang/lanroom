package server

import (
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lanroom/web"
)

const pageCSP = "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
const fileCSP = "sandbox; default-src 'none'"

type Config struct {
	Port        int
	DataDir     string
	LaunchToken string
}

type Server struct {
	cfg     Config
	store   *Store
	hub     *Hub
	uploads *UploadManager
	limiter *Limiter

	launchMu    sync.Mutex
	launchToken string

	shutdownCh   chan struct{}
	shutdownOnce sync.Once
	notifyOnce   sync.Once
	stopCleanup  chan struct{}
	cleanupDone  chan struct{}
	closeOnce    sync.Once

	filesDir  string
	thumbsDir string
	tmpDir    string
	handler   http.Handler
}

func NewServer(cfg Config) (*Server, error) {
	if cfg.Port <= 0 {
		return nil, errors.New("invalid port")
	}
	if cfg.DataDir == "" {
		return nil, errors.New("data dir is required")
	}
	if err := ensureDir(cfg.DataDir); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	filesDir := filepath.Join(cfg.DataDir, "files")
	thumbsDir := filepath.Join(cfg.DataDir, "thumbs")
	tmpDir := filepath.Join(cfg.DataDir, "tmp")
	for _, d := range []string{filesDir, thumbsDir, tmpDir} {
		if err := ensureDir(d); err != nil {
			return nil, fmt.Errorf("create data subdir: %w", err)
		}
	}
	// In-flight uploads only exist in memory. Anything left in tmp/ is from a crash or hard kill.
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(tmpDir, e.Name()))
		}
	}
	store, err := OpenStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	launch := cfg.LaunchToken
	if launch == "" {
		launch = randomToken(24)
	}
	s := &Server{
		cfg:         cfg,
		store:       store,
		limiter:     NewLimiter(),
		launchToken: launch,
		shutdownCh:  make(chan struct{}),
		stopCleanup: make(chan struct{}),
		cleanupDone: make(chan struct{}),
		filesDir:    filesDir,
		thumbsDir:   thumbsDir,
		tmpDir:      tmpDir,
	}
	s.hub = NewHub()
	s.hub.onPresence = s.broadcastPresence
	s.hub.onDeviceGone = func(deviceID string) {
		_ = s.store.TouchDeviceSeen(deviceID)
	}
	s.uploads = NewUploadManager(s, tmpDir, filesDir, thumbsDir)
	s.runCleanup()
	go s.cleanupLoop()
	s.handler = s.buildHandler()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) ShutdownChan() <-chan struct{} { return s.shutdownCh }

func (s *Server) RequestShutdown() {
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
}

// Close releases background resources. Call after HTTP server has been shut down.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.stopCleanup)
		<-s.cleanupDone
		s.uploads.Close()
		s.hub.CloseAll()
		if s.store != nil {
			_ = s.store.Close()
		}
	})
}

func (s *Server) cleanupLoop() {
	defer close(s.cleanupDone)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCleanup:
			return
		case <-ticker.C:
			s.runCleanup()
		}
	}
}

// runCleanup expires files, removes their disk content and notifies clients.
func (s *Server) runCleanup() {
	now := nowMs()
	s.uploads.CleanupStale(now)
	ids, err := s.store.ExpireDueFiles(now)
	if err != nil {
		log.Printf("cleanup expire files: %v", err)
		return
	}
	for _, id := range ids {
		s.removeFileFromDisk(id)
		msgs, err := s.store.GetMessagesByFileID(id)
		if err != nil {
			log.Printf("cleanup messages for file %s: %v", id, err)
			continue
		}
		for _, m := range msgs {
			s.hub.Broadcast(map[string]any{"type": "message_updated", "message": m})
		}
	}
}

func (s *Server) removeFileFromDisk(id string) {
	removeIfExists(filepath.Join(s.filesDir, id))
	removeIfExists(filepath.Join(s.thumbsDir, id))
}

// broadcastPresence sends the current unique online participants to all clients.
func (s *Server) broadcastPresence() {
	s.hub.Broadcast(map[string]any{"type": "presence", "online": s.onlineList()})
}

func (s *Server) onlineList() []Participant {
	keys := s.hub.OnlineKeys()
	now := nowMs()
	hasHost := false
	seen := make(map[string]bool)
	var out []Participant
	for _, k := range keys {
		if k.Type == "host" {
			hasHost = true
			continue
		}
		if k.Type == "device" && !seen[k.ID] {
			seen[k.ID] = true
			d, err := s.store.GetDeviceByID(k.ID)
			if err != nil || d == nil || d.State != DeviceStateActive {
				continue
			}
			muted, mu := d.MutedState(now)
			out = append(out, Participant{Type: "device", ID: d.ID, Nickname: d.Nickname, Muted: muted, MutedUntil: mu})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Nickname == out[j].Nickname {
			return out[i].ID < out[j].ID
		}
		return out[i].Nickname < out[j].Nickname
	})
	if hasHost {
		out = append([]Participant{{Type: "host", ID: "host", Nickname: "房主"}}, out...)
	}
	if out == nil {
		out = []Participant{}
	}
	return out
}

func (s *Server) participantForDevice(d *Device) Participant {
	muted, mu := d.MutedState(nowMs())
	return Participant{Type: "device", ID: d.ID, Nickname: d.Nickname, Muted: muted, MutedUntil: mu}
}

func (s *Server) notifyDeviceUpdated(d *Device) {
	if d == nil {
		return
	}
	s.hub.SendTo("device", d.ID, map[string]any{"type": "you_updated", "me": s.participantForDevice(d)})
}

// ---------- routing & middleware ----------

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/host", s.handleHostAuth)

	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("POST /api/join", s.handleJoin)
	mux.HandleFunc("POST /api/device/recover", s.handleRecover)
	mux.HandleFunc("GET /api/messages", s.handleListMessages)
	mux.HandleFunc("DELETE /api/messages/{seq}", s.handleDeleteMessage)

	mux.HandleFunc("POST /api/uploads", s.handleUploadInit)
	mux.HandleFunc("GET /api/uploads/{id}", s.handleUploadStatus)
	mux.HandleFunc("PUT /api/uploads/{id}/chunks/{index}", s.handleUploadChunk)
	mux.HandleFunc("PUT /api/uploads/{id}/thumb", s.handleUploadThumb)
	mux.HandleFunc("POST /api/uploads/{id}/complete", s.handleUploadComplete)
	mux.HandleFunc("DELETE /api/uploads/{id}", s.handleUploadCancel)

	mux.HandleFunc("GET /api/files/{id}", s.handleGetFile)
	mux.HandleFunc("GET /api/files/{id}/thumb", s.handleGetThumb)
	mux.HandleFunc("DELETE /api/files/{id}", s.handleDeleteFile)

	mux.HandleFunc("POST /api/local/relaunch", s.handleLocalRelaunch)

	mux.HandleFunc("GET /api/admin/overview", s.handleAdminOverview)
	mux.HandleFunc("GET /api/admin/qr", s.handleAdminQR)
	mux.HandleFunc("GET /api/admin/devices", s.handleAdminDevices)
	mux.HandleFunc("PATCH /api/admin/devices/{id}", s.handleAdminRenameDevice)
	mux.HandleFunc("POST /api/admin/devices/{id}/mute", s.handleAdminMuteDevice)
	mux.HandleFunc("POST /api/admin/devices/{id}/unmute", s.handleAdminUnmuteDevice)
	mux.HandleFunc("POST /api/admin/devices/{id}/kick", s.handleAdminKickDevice)
	mux.HandleFunc("GET /api/admin/files", s.handleAdminFiles)
	mux.HandleFunc("PUT /api/admin/settings", s.handleAdminUpdateSettings)
	mux.HandleFunc("PUT /api/admin/announcement", s.handleAdminSetAnnouncement)
	mux.HandleFunc("POST /api/admin/invite/rotate", s.handleAdminRotateInvite)
	mux.HandleFunc("POST /api/admin/clear/messages", s.handleAdminClearMessages)
	mux.HandleFunc("POST /api/admin/clear/files", s.handleAdminClearFiles)
	mux.HandleFunc("POST /api/admin/open-data-dir", s.handleAdminOpenDataDir)
	mux.HandleFunc("POST /api/admin/shutdown", s.handleAdminShutdown)

	mux.HandleFunc("/api/", s.handleAPINotFound)
	mux.HandleFunc("/ws", s.handleWS)
	mux.HandleFunc("/host", s.handleHostPage)
	mux.HandleFunc("/", s.handleSPA)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", pageCSP)

		if strings.HasPrefix(r.URL.Path, "/api/") {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
			default:
				if r.Header.Get("X-LanRoom") != "1" {
					writeJSONError(w, http.StatusForbidden, "forbidden", "缺少必要的请求头")
					return
				}
				if !sameOrigin(r) {
					writeJSONError(w, http.StatusForbidden, "forbidden", "非法来源")
					return
				}
			}
		}
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				// Headers may already be written; nothing else can be done reliably here.
			}
		}()
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleAPINotFound(w http.ResponseWriter, r *http.Request) {
	writeJSONError(w, http.StatusNotFound, "not_found", "接口不存在")
}

func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request) {
	data, err := web.FS.ReadFile("index.html")
	if err != nil {
		http.Error(w, "界面资源缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, name string) {
	data, err := web.FS.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch name {
	case "app.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case "app.css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) serveForbiddenPage(w http.ResponseWriter, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s · LanRoom</title>
<style>body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#f4f5f8;color:#1c2333;font-family:-apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei",sans-serif;padding:24px}main{max-width:440px;background:#fff;border:1px solid #e4e7ef;border-radius:16px;padding:28px;box-shadow:0 10px 30px rgba(20,30,60,.06)}h1{font-size:18px;margin:0 0 10px}p{font-size:14px;line-height:1.7;color:#5b6478;margin:0 0 16px}a{color:#4f5bd5;font-size:14px;text-decoration:none}</style></head>
<body><main><h1>%s</h1><p>%s</p><a href="/">返回 LanRoom 入口</a></main></body></html>`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
}

func (s *Server) handleHostPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, err := s.requireAdmin(r); err != nil {
		s.serveForbiddenPage(w, "仅房主本机可访问控制台", "请在运行 LanRoom 的电脑上打开程序提供的控制台地址；如需重新进入，请重新运行可执行文件。")
		return
	}
	s.serveIndex(w, r)
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case r.URL.Path == "/app.js":
		s.serveAsset(w, r, "app.js")
	case r.URL.Path == "/app.css":
		s.serveAsset(w, r, "app.css")
	case r.URL.Path == "/favicon.ico":
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/j/"):
		s.serveIndex(w, r)
	default:
		http.NotFound(w, r)
	}
}

// ---------- network helpers ----------

type NetworkInfo struct {
	Name    string `json:"name"`
	IP      string `json:"ip"`
	Primary bool   `json:"primary"`
}

func (s *Server) Networks() []NetworkInfo {
	var out []NetworkInfo
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	primaryIP := ""
	if c, err := net.Dial("udp4", "10.255.255.255:1"); err == nil {
		if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
			primaryIP = ua.IP.String()
		}
		_ = c.Close()
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() {
				continue
			}
			out = append(out, NetworkInfo{Name: iface.Name, IP: ip4.String(), Primary: ip4.String() == primaryIP})
		}
	}
	hasPrimary := false
	for _, n := range out {
		if n.Primary {
			hasPrimary = true
			break
		}
	}
	if !hasPrimary && len(out) > 0 {
		out[0].Primary = true
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Primary != out[j].Primary {
			return out[i].Primary
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (s *Server) networkByIP(ip string) (NetworkInfo, bool) {
	for _, n := range s.Networks() {
		if n.IP == ip {
			return n, true
		}
	}
	return NetworkInfo{}, false
}

func (s *Server) inviteURL(ip string) string {
	rs, err := s.store.GetSettings()
	if err != nil {
		return ""
	}
	return fmt.Sprintf("http://%s/j/%s", net.JoinHostPort(ip, fmt.Sprint(s.cfg.Port)), rs.InviteCode)
}

// ---------- exported lifecycle / info helpers ----------

func NewLaunchToken() string { return randomToken(24) }

func (s *Server) InviteURL(ip string) string { return s.inviteURL(ip) }

// NotifyStopping tells connected clients that the room is closing (at most once).
func (s *Server) NotifyStopping() {
	s.notifyOnce.Do(func() {
		s.hub.Broadcast(map[string]any{"type": "server_stopping", "message": "房主已关闭房间"})
	})
}

func (s *Server) CloseUploads()     { s.uploads.Close() }
func (s *Server) CloseConnections() { s.hub.CloseAll() }

func (s *Server) shutdownWithNotice() {
	s.NotifyStopping()
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.RequestShutdown()
	}()
}
