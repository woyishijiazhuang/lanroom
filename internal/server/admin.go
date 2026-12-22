package server

import (
	"log"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	qrcode "github.com/skip2/go-qrcode"
)

func (s *Server) deviceDTO(d *Device, online bool) DeviceDTO {
	muted, mu := d.MutedState(nowMs())
	return DeviceDTO{
		ID:         d.ID,
		Nickname:   d.Nickname,
		Online:     online,
		Muted:      muted,
		MutedUntil: mu,
		CreatedAt:  d.CreatedAt,
		LastSeenAt: d.LastSeenAt,
		LastIP:     d.LastIP,
		UserAgent:  d.UserAgent,
	}
}

func (s *Server) adminDeviceList() ([]DeviceDTO, error) {
	devices, err := s.store.ListActiveDevices()
	if err != nil {
		return nil, err
	}
	online := s.hub.OnlineSet()
	out := make([]DeviceDTO, 0, len(devices))
	for _, d := range devices {
		out = append(out, s.deviceDTO(d, online[OnlineKey{Type: "device", ID: d.ID}]))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		return out[i].LastSeenAt > out[j].LastSeenAt
	})
	return out, nil
}

func (s *Server) activeDevice(id string) (*Device, error) {
	d, err := s.store.GetDeviceByID(id)
	if err != nil {
		return nil, err
	}
	if d == nil || d.State != DeviceStateActive {
		return nil, nil
	}
	return d, nil
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设置失败")
		return
	}
	devices, err := s.store.ListActiveDevices()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	fileCount, used, err := s.store.UsedStorage()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取存储统计失败")
		return
	}
	free, _ := diskFreeBytes(s.cfg.DataDir)
	dataDir, _ := filepath.Abs(s.cfg.DataDir)
	online := s.onlineList()
	writeJSON(w, http.StatusOK, map[string]any{
		"room":        rs.Public(),
		"invite_code": rs.InviteCode,
		"port":        s.cfg.Port,
		"data_dir":    dataDir,
		"networks":    s.Networks(),
		"stats": map[string]any{
			"online":          len(online),
			"devices":         len(devices),
			"files":           fileCount,
			"files_bytes":     used,
			"reserved_bytes":  s.uploads.ReservedBytes(),
			"disk_free_bytes": free,
			"version":         AppVersion,
		},
	})
}

func (s *Server) handleAdminQR(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))
	if _, ok := s.networkByIP(ip); !ok {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请选择有效的局域网地址")
		return
	}
	url := s.inviteURL(ip)
	png, err := qrcode.Encode(url, qrcode.Medium, 720)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "生成二维码失败")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

func (s *Server) handleAdminDevices(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	list, err := s.adminDeviceList()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": list})
}

func (s *Server) handleAdminRenameDevice(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	var req struct {
		Nickname string `json:"nickname"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	nickname := cleanNickname(req.Nickname)
	if nickname == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "昵称不能为空")
		return
	}
	d, err := s.activeDevice(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	if d == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "设备不存在或已被移出")
		return
	}
	if err := s.store.RenameDevice(d.ID, nickname); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "修改昵称失败")
		return
	}
	d.Nickname = nickname
	s.notifyDeviceUpdated(d)
	s.broadcastPresence()
	online := s.hub.OnlineSet()[OnlineKey{Type: "device", ID: d.ID}]
	writeJSON(w, http.StatusOK, map[string]any{"device": s.deviceDTO(d, online)})
}

func (s *Server) handleAdminMuteDevice(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	var req struct {
		DurationMinutes int64 `json:"duration_minutes"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	if req.DurationMinutes < 0 || req.DurationMinutes > 43200 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "禁言时长不合法")
		return
	}
	d, err := s.activeDevice(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	if d == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "设备不存在或已被移出")
		return
	}
	var until int64
	if req.DurationMinutes > 0 {
		until = nowMs() + req.DurationMinutes*60_000
	}
	if err := s.store.SetDeviceMuted(d.ID, &until); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "设置禁言失败")
		return
	}
	d.MutedUntil = &until
	s.uploads.CancelByOwner("device", d.ID)
	s.notifyDeviceUpdated(d)
	s.broadcastPresence()
	online := s.hub.OnlineSet()[OnlineKey{Type: "device", ID: d.ID}]
	writeJSON(w, http.StatusOK, map[string]any{"device": s.deviceDTO(d, online)})
}

func (s *Server) handleAdminUnmuteDevice(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	d, err := s.activeDevice(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	if d == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "设备不存在或已被移出")
		return
	}
	if err := s.store.SetDeviceMuted(d.ID, nil); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "解除禁言失败")
		return
	}
	d.MutedUntil = nil
	s.notifyDeviceUpdated(d)
	s.broadcastPresence()
	online := s.hub.OnlineSet()[OnlineKey{Type: "device", ID: d.ID}]
	writeJSON(w, http.StatusOK, map[string]any{"device": s.deviceDTO(d, online)})
}

func (s *Server) handleAdminKickDevice(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	d, err := s.activeDevice(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设备失败")
		return
	}
	if d == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "设备不存在或已被移出")
		return
	}
	if _, err := s.store.KickDevice(d.ID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "踢出设备失败")
		return
	}
	s.uploads.CancelByOwner("device", d.ID)
	s.hub.Disconnect("device", d.ID, map[string]any{
		"type":    "session_revoked",
		"reason":  "kicked",
		"message": "你已被房主移出房间",
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminFiles(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	files, err := s.store.ListActiveFiles()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取文件列表失败")
		return
	}
	_, used, _ := s.store.UsedStorage()
	writeJSON(w, http.StatusOK, map[string]any{
		"files":          files,
		"used_bytes":     used,
		"reserved_bytes": s.uploads.ReservedBytes(),
	})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	var req struct {
		RoomName       string `json:"room_name"`
		FileTTLSeconds int64  `json:"file_ttl_seconds"`
		MaxFileSize    int64  `json:"max_file_size"`
		TotalStorage   int64  `json:"total_storage"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	name := cleanRoomName(req.RoomName)
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "房间名不能为空")
		return
	}
	if req.FileTTLSeconds < 0 || req.FileTTLSeconds > 366*86400 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "文件过期时间不合法")
		return
	}
	if req.MaxFileSize < MinFileSizeLimit || req.MaxFileSize > MaxTotalStorage {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "单文件大小上限不合法")
		return
	}
	if req.TotalStorage < req.MaxFileSize || req.TotalStorage > MaxTotalStorage {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "总存储上限不合法（不能小于单文件上限）")
		return
	}
	if err := s.store.UpdateRoomSettings(name, req.FileTTLSeconds, req.MaxFileSize, req.TotalStorage); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "保存设置失败")
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设置失败")
		return
	}
	s.hub.Broadcast(map[string]any{"type": "room_updated", "room": rs.Public()})
	writeJSON(w, http.StatusOK, map[string]any{"room": rs.Public(), "invite_code": rs.InviteCode})
}

// handleAdminSetAnnouncement sets or clears the pinned announcement shown at the top of the chat.
func (s *Server) handleAdminSetAnnouncement(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	text := strings.ReplaceAll(req.Text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > MaxAnnouncementRunes {
		writeJSONError(w, http.StatusBadRequest, "announcement_too_long", "公告最多 500 字")
		return
	}
	if err := s.store.SetAnnouncement(text); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "保存公告失败")
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取房间设置失败")
		return
	}
	s.hub.Broadcast(map[string]any{"type": "room_updated", "room": rs.Public()})
	writeJSON(w, http.StatusOK, map[string]any{"room": rs.Public()})
}

func (s *Server) handleAdminRotateInvite(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	code := randomToken(9)
	if err := s.store.SetInviteCode(code); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "轮换邀请码失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invite_code": code})
}

func (s *Server) handleAdminClearMessages(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	if err := s.store.DeleteAllMessages(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "清空聊天记录失败")
		return
	}
	s.hub.Broadcast(map[string]any{"type": "chat_cleared"})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) broadcastFileUpdate(fileID string) {
	msgs, err := s.store.GetMessagesByFileID(fileID)
	if err != nil {
		log.Printf("messages for file %s: %v", fileID, err)
		return
	}
	for _, m := range msgs {
		s.hub.Broadcast(map[string]any{"type": "message_updated", "message": m})
	}
}

func (s *Server) handleAdminClearFiles(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	ids, err := s.store.ClearActiveFiles(nowMs())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "清空文件失败")
		return
	}
	for _, id := range ids {
		s.removeFileFromDisk(id)
		s.broadcastFileUpdate(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(ids)})
}

func (s *Server) handleAdminOpenDataDir(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	dir, err := filepath.Abs(s.cfg.DataDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "数据目录不可用")
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", dir)
	case "windows":
		cmd = exec.Command("explorer", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "open_failed", "无法打开文件管理器："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminShutdown(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdminUser(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	s.shutdownWithNotice()
}
