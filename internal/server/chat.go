package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type wsInbound struct {
	Type        string `json:"type"`
	ClientMsgID string `json:"client_msg_id"`
	Text        string `json:"text"`
	AfterSeq    int64  `json:"after_seq"`
}

func (s *Server) handleWSMessage(c *wsClient, data []byte) {
	var in wsInbound
	if err := json.Unmarshal(data, &in); err != nil {
		wsSendError(c, "bad_request", "消息格式错误", "")
		return
	}
	switch in.Type {
	case "ping":
		_ = c.enqueue(map[string]any{"type": "pong"})
	case "sync":
		s.wsSendSync(c)
	case "send":
		s.wsHandleText(c, in)
	default:
		wsSendError(c, "bad_request", "未知的消息类型", "")
	}
}

func wsSendError(c *wsClient, code, message, clientMsgID string) {
	evt := map[string]any{"type": "error", "code": code, "message": message}
	if clientMsgID != "" {
		evt["client_msg_id"] = clientMsgID
	}
	_ = c.enqueue(evt)
}

// wsParticipant loads fresh participant state for a websocket client.
func (s *Server) wsParticipant(c *wsClient) (*Participant, error) {
	if c.ptype == "host" {
		return &Participant{Type: "host", ID: "host", Nickname: "房主"}, nil
	}
	d, err := s.store.GetDeviceByID(c.pid)
	if err != nil {
		return nil, err
	}
	if d == nil || d.State != DeviceStateActive {
		return nil, errKicked
	}
	muted, mu := d.MutedState(nowMs())
	return &Participant{Type: "device", ID: d.ID, Nickname: d.Nickname, Muted: muted, MutedUntil: mu}, nil
}

func (s *Server) disconnectForKick(c *wsClient) {
	payload := map[string]any{"type": "session_revoked", "reason": "kicked", "message": "你已被房主移出房间"}
	s.hub.Disconnect(c.ptype, c.pid, payload)
}

func (s *Server) wsSendSync(c *wsClient) {
	p, err := s.wsParticipant(c)
	if err != nil {
		if errors.Is(err, errKicked) || err == errKicked {
			s.disconnectForKick(c)
			return
		}
		wsSendError(c, "internal", "同步失败", "")
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		wsSendError(c, "internal", "同步失败", "")
		return
	}
	msgs, hasMore, err := s.store.ListMessagesBefore(0, SyncMessageLimit)
	if err != nil {
		log.Printf("sync messages: %v", err)
		wsSendError(c, "internal", "同步失败", "")
		return
	}
	var latest int64
	if len(msgs) > 0 {
		latest = msgs[len(msgs)-1].Seq
	}
	_ = c.enqueue(map[string]any{
		"type":       "sync",
		"me":         p,
		"room":       rs.Public(),
		"online":     s.onlineList(),
		"messages":   msgs,
		"has_more":   hasMore,
		"latest_seq": latest,
	})
}

func (s *Server) wsHandleText(c *wsClient, in wsInbound) {
	clientMsgID := strings.TrimSpace(in.ClientMsgID)
	if len(clientMsgID) > 100 {
		clientMsgID = clientMsgID[:100]
	}
	text := strings.ReplaceAll(in.Text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		wsSendError(c, "empty_message", "不能发送空消息", clientMsgID)
		return
	}
	if utf8.RuneCountInString(text) > MaxMessageRunes {
		wsSendError(c, "message_too_long", "消息过长（最多 2000 字）", clientMsgID)
		return
	}
	p, err := s.wsParticipant(c)
	if err != nil {
		if errors.Is(err, errKicked) || err == errKicked {
			s.disconnectForKick(c)
			return
		}
		wsSendError(c, "internal", "发送失败", clientMsgID)
		return
	}
	if err := canSend(p); err != nil {
		var ae *authError
		if errors.As(err, &ae) {
			wsSendError(c, ae.Code, ae.Message, clientMsgID)
		}
		return
	}
	sender := textSender{Type: p.Type, ID: p.ID, Nickname: p.Nickname}
	if p.Type == "host" {
		sender.ID = "host"
		sender.Nickname = "房主"
	}
	// Idempotent retry: if this client_msg_id already exists, acknowledge only to sender.
	if clientMsgID != "" {
		if existing, err := s.store.findMessageByClientID(sender.Type, sender.ID, clientMsgID); err == nil && existing != nil {
			_ = c.enqueue(map[string]any{"type": "message", "message": *existing})
			return
		}
	}
	if !s.limiter.Allow("text:"+p.Key(), 12, 5*time.Second) {
		wsSendError(c, "rate_limited", "发送太快了，请稍等片刻", clientMsgID)
		return
	}
	msg, created, err := s.store.InsertTextMessage(sender, clientMsgID, text)
	if err != nil {
		log.Printf("insert message: %v", err)
		wsSendError(c, "internal", "消息保存失败", clientMsgID)
		return
	}
	if created {
		s.hub.Broadcast(map[string]any{"type": "message", "message": msg})
	} else {
		_ = c.enqueue(map[string]any{"type": "message", "message": msg})
	}
}

// handleListMessages returns older history for pagination.
func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r); !ok {
		return
	}
	q := r.URL.Query()
	limit := HistoryPageLimit
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > MaxHistoryPageLimit {
		limit = MaxHistoryPageLimit
	}
	var before int64
	if v := q.Get("before_seq"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "before_seq 不合法")
			return
		}
		before = n
	}
	msgs, hasMore, err := s.store.ListMessagesBefore(before, limit)
	if err != nil {
		log.Printf("list messages: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取消息失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "has_more": hasMore})
}

// handleDeleteMessage deletes a message owned by the caller, or any message for the host.
func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq <= 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "消息序号不合法")
		return
	}
	msg, err := s.store.GetMessageBySeq(seq)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "not_found", "消息不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取消息失败")
		return
	}
	allowed := p.Type == "host" || (msg.SenderType == "device" && msg.SenderID == p.ID)
	if !allowed {
		writeJSONError(w, http.StatusForbidden, "forbidden", "只能删除自己的消息")
		return
	}
	if msg.Deleted {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
		return
	}
	fresh, fileID, err := s.store.MarkMessageDeleted(seq, nowMs())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "删除消息失败")
		return
	}
	if fileID != "" {
		s.removeFileFromDisk(fileID)
	}
	s.hub.Broadcast(map[string]any{"type": "message_updated", "message": fresh})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": fresh})
}

// ---------- file serving & deletion ----------

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	f, err := s.store.GetFileByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取文件失败")
		return
	}
	if f == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "文件不存在")
		return
	}
	if f.Deleted {
		writeJSONError(w, http.StatusGone, "file_expired", "文件已过期或已删除")
		return
	}
	diskPath := filepath.Join(s.filesDir, f.ID)
	fh, err := os.Open(diskPath)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "文件不存在或已被清理")
		return
	}
	defer fh.Close()
	stat, err := fh.Stat()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取文件失败")
		return
	}
	safeMime, safeImage := sniffSafeImage(diskPath)
	inline := r.URL.Query().Get("inline") == "1" && f.Kind == "image" && safeImage
	disp := "attachment"
	ctype := "application/octet-stream"
	if inline {
		disp = "inline"
		ctype = safeMime
	}
	disposition := mime.FormatMediaType(disp, map[string]string{"filename": f.Name})
	if disposition == "" {
		disposition = disp
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Content-Security-Policy", fileCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, "", time.UnixMilli(f.CreatedAt), fh)
	_ = stat
}

func (s *Server) handleGetThumb(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	f, err := s.store.GetFileByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取文件失败")
		return
	}
	if f == nil || f.Deleted || !f.HasThumb {
		writeJSONError(w, http.StatusNotFound, "not_found", "缩略图不存在")
		return
	}
	thumbPath := filepath.Join(s.thumbsDir, f.ID)
	data, err := os.ReadFile(thumbPath)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "缩略图不存在")
		return
	}
	thumbMime, ok := sniffThumbImage(data)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "缩略图不存在")
		return
	}
	w.Header().Set("Content-Type", thumbMime)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": "thumb"}))
	w.Header().Set("Content-Security-Policy", fileCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeContent(w, r, "", time.UnixMilli(f.CreatedAt), strings.NewReader(string(data)))
}

// handleDeleteFile marks a file deleted (owner or host) and notifies affected messages.
func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	f, err := s.store.GetFileByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取文件失败")
		return
	}
	if f == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "文件不存在")
		return
	}
	allowed := p.Type == "host" || (f.UploaderType == "device" && f.UploaderID == p.ID)
	if !allowed {
		writeJSONError(w, http.StatusForbidden, "forbidden", "只能删除自己上传的文件")
		return
	}
	if err := s.markFileDeletedAndBroadcast(id, nowMs()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "删除文件失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) markFileDeletedAndBroadcast(id string, now int64) error {
	if _, err := s.store.MarkFileDeleted(id, now); err != nil {
		return err
	}
	s.removeFileFromDisk(id)
	msgs, err := s.store.GetMessagesByFileID(id)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		s.hub.Broadcast(map[string]any{"type": "message_updated", "message": m})
	}
	return nil
}
