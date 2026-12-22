package server

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const uploadReadTimeout = 5 * time.Minute

type UploadManager struct {
	s         *Server
	tmpDir    string
	filesDir  string
	thumbsDir string

	mu       sync.Mutex
	sessions map[string]*UploadSession
}

type UploadSession struct {
	mu sync.Mutex

	ID            string
	OwnerTyp      string
	OwnerID       string
	Name          string
	Mime          string
	Kind          string // requested kind: image | file
	Size          int64
	ThumbSize     int64
	ChunkSize     int64
	TotalChunks   int
	Received      []bool
	ReceivedCount int
	ThumbUploaded bool
	ThumbMime     string
	State         string // active | done | canceled
	File          *os.File
	MainPath      string
	ThumbPath     string
	CreatedAt     int64
	UpdatedAt     int64
}

func NewUploadManager(s *Server, tmpDir, filesDir, thumbsDir string) *UploadManager {
	return &UploadManager{
		s:         s,
		tmpDir:    tmpDir,
		filesDir:  filesDir,
		thumbsDir: thumbsDir,
		sessions:  make(map[string]*UploadSession),
	}
}

func (m *UploadManager) ReservedBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var total int64
	for _, sess := range m.sessions {
		total += sess.Size
	}
	return total
}

func (m *UploadManager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

type uploadInitRequest struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Mime      string `json:"mime"`
	Kind      string `json:"kind"`
	ThumbSize int64  `json:"thumb_size"`
}

type uploadInitResponse struct {
	UploadID    string `json:"upload_id"`
	ChunkSize   int64  `json:"chunk_size"`
	TotalChunks int    `json:"total_chunks"`
	Size        int64  `json:"size"`
}

func (s *Server) handleUploadInit(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := canSend(p); err != nil {
		writeAuthError(w, err)
		return
	}
	if !s.limiter.Allow("upload-init:"+p.Key(), 60, time.Minute) {
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "上传请求过于频繁，请稍后再试")
		return
	}
	var req uploadInitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "请求格式有误")
		return
	}
	rs, err := s.store.GetSettings()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "读取设置失败")
		return
	}
	name := sanitizeFilename(req.Name)
	if req.Size < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "文件大小不合法")
		return
	}
	if req.Size > rs.MaxFileSize {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "file_too_large", fmt.Sprintf("文件超过单文件上限（%s）", humanBytes(rs.MaxFileSize)))
		return
	}
	kind := "file"
	if req.Kind == "image" {
		kind = "image"
	}
	thumbSize := req.ThumbSize
	if kind != "image" {
		thumbSize = 0
	}
	if thumbSize < 0 || thumbSize > MaxThumbSize {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "缩略图大小不合法")
		return
	}
	mime := req.Mime
	if len(mime) > 120 {
		mime = mime[:120]
	}

	resp, err := s.uploads.Init(p, name, req.Size, mime, kind, thumbSize, rs)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (m *UploadManager) Init(p *Participant, name string, size int64, mime, kind string, thumbSize int64, rs RoomSettings) (*uploadInitResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if size > rs.MaxFileSize {
		return nil, &authError{http.StatusRequestEntityTooLarge, "file_too_large", "文件超过单文件上限"}
	}
	// Count sessions currently in flight for quota reservation and per-owner concurrency.
	// Entries are removed as soon as a session completes or is cancelled, so a transient
	// over-count for a few microseconds is safe (conservative).
	ownerActive := 0
	var reserved int64
	for _, sess := range m.sessions {
		reserved += sess.Size
		if sess.OwnerTyp == p.Type && sess.OwnerID == p.ID {
			ownerActive++
		}
	}
	if ownerActive >= 4 {
		return nil, &authError{http.StatusTooManyRequests, "too_many_uploads", "同时上传的文件过多，请等待完成后再试"}
	}
	_, used, err := m.s.store.UsedStorage()
	if err != nil {
		return nil, err
	}
	if used+reserved+size > rs.TotalStorage {
		remaining := rs.TotalStorage - used - reserved
		if remaining < 0 {
			remaining = 0
		}
		return nil, &authError{http.StatusInsufficientStorage, "quota_exceeded", fmt.Sprintf("房间存储空间不足（剩余配额 %s）", humanBytes(remaining))}
	}
	free, err := diskFreeBytes(m.s.cfg.DataDir)
	if err != nil {
		log.Printf("disk free check: %v", err)
	} else if free < size+DiskSafetyMargin {
		return nil, &authError{http.StatusInsufficientStorage, "disk_full", "房主磁盘剩余空间不足，无法上传该文件"}
	}
	id := randomHex(12)
	mainPath := filepath.Join(m.tmpDir, id+".part")
	thumbPath := filepath.Join(m.tmpDir, id+".thumb")
	f, err := os.OpenFile(mainPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create temp upload file: %w", err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		_ = os.Remove(mainPath)
		return nil, fmt.Errorf("prepare temp upload file: %w", err)
	}
	totalChunks := 0
	if size > 0 {
		totalChunks = int((size + ChunkSize - 1) / ChunkSize)
	}
	now := nowMs()
	sess := &UploadSession{
		ID:          id,
		OwnerTyp:    p.Type,
		OwnerID:     p.ID,
		Name:        name,
		Mime:        mime,
		Kind:        kind,
		Size:        size,
		ThumbSize:   thumbSize,
		ChunkSize:   ChunkSize,
		TotalChunks: totalChunks,
		Received:    make([]bool, totalChunks),
		State:       "active",
		File:        f,
		MainPath:    mainPath,
		ThumbPath:   thumbPath,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	m.sessions[id] = sess
	return &uploadInitResponse{UploadID: id, ChunkSize: ChunkSize, TotalChunks: totalChunks, Size: size}, nil
}

func (m *UploadManager) find(id string) *UploadSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

func (m *UploadManager) delete(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}

func (s *UploadSession) ownedBy(p *Participant) bool {
	return s.OwnerTyp == p.Type && s.OwnerID == p.ID
}

// cleanupLocked closes and removes temp files. Caller must hold sess.mu.
func (m *UploadManager) cleanupLocked(sess *UploadSession) {
	if sess.File != nil {
		_ = sess.File.Close()
		sess.File = nil
	}
	_ = os.Remove(sess.MainPath)
	_ = os.Remove(sess.ThumbPath)
}

func (s *Server) handleUploadStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	sess := s.uploads.find(id)
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "upload_not_found", "上传会话不存在或已失效")
		return
	}
	if !sess.ownedBy(p) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "无权访问该上传")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.State != "active" {
		writeJSONError(w, http.StatusGone, "upload_expired", "上传会话已结束")
		return
	}
	received := make([]int, 0, sess.ReceivedCount)
	for i, got := range sess.Received {
		if got {
			received = append(received, i)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"upload_id":      sess.ID,
		"size":           sess.Size,
		"chunk_size":     sess.ChunkSize,
		"total_chunks":   sess.TotalChunks,
		"received":       received,
		"thumb_uploaded": sess.ThumbUploaded,
		"thumb_size":     sess.ThumbSize,
	})
}

func (s *Server) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := canSend(p); err != nil {
		writeAuthError(w, err)
		return
	}
	id := r.PathValue("id")
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || idx < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_chunk", "分片序号不合法")
		return
	}
	sess := s.uploads.find(id)
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "upload_not_found", "上传会话不存在或已失效")
		return
	}
	if !sess.ownedBy(p) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "无权访问该上传")
		return
	}

	// Bound each chunk request so a stalled client cannot hold the session forever.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(uploadReadTimeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.State != "active" {
		writeJSONError(w, http.StatusConflict, "upload_closed", "上传会话已结束")
		return
	}
	if idx >= sess.TotalChunks {
		writeJSONError(w, http.StatusBadRequest, "bad_chunk", "分片序号超出范围")
		return
	}
	offset := int64(idx) * sess.ChunkSize
	expected := sess.Size - offset
	if expected > sess.ChunkSize {
		expected = sess.ChunkSize
	}
	if r.ContentLength >= 0 && r.ContentLength != expected {
		writeJSONError(w, http.StatusBadRequest, "bad_chunk", "分片长度不正确")
		return
	}
	if err := writeChunkAt(sess.File, r.Body, offset, expected); err != nil {
		var ce *authError
		if errors.As(err, &ce) {
			writeAuthError(w, ce)
		} else {
			log.Printf("write chunk: %v", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "写入分片失败，请重试")
		}
		return
	}
	if !sess.Received[idx] {
		sess.Received[idx] = true
		sess.ReceivedCount++
	}
	sess.UpdatedAt = nowMs()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "index": idx})
}

// writeChunkAt streams exactly expected bytes from body to f at offset using a fixed buffer.
func writeChunkAt(f *os.File, body io.Reader, offset, expected int64) error {
	if expected == 0 {
		return nil
	}
	buf := make([]byte, 256*1024)
	var written int64
	for written < expected {
		want := int64(len(buf))
		if remain := expected - written; remain < want {
			want = remain
		}
		n, readErr := body.Read(buf[:want])
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], offset+written); err != nil {
				return &authError{http.StatusInsufficientStorage, "write_failed", "写入文件失败，可能磁盘空间不足"}
			}
			written += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if written != expected {
					return &authError{http.StatusBadRequest, "bad_chunk", "分片数据不完整"}
				}
				break
			}
			return &authError{http.StatusBadRequest, "bad_chunk", "读取分片数据失败"}
		}
	}
	// Detect trailing bytes (Content-Length absent and body sent more than expected).
	var extra [1]byte
	n, _ := body.Read(extra[:])
	if n > 0 {
		return &authError{http.StatusBadRequest, "bad_chunk", "分片长度超出预期"}
	}
	return nil
}

func (s *Server) handleUploadThumb(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := canSend(p); err != nil {
		writeAuthError(w, err)
		return
	}
	id := r.PathValue("id")
	sess := s.uploads.find(id)
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "upload_not_found", "上传会话不存在或已失效")
		return
	}
	if !sess.ownedBy(p) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "无权访问该上传")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(uploadReadTimeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.State != "active" {
		writeJSONError(w, http.StatusConflict, "upload_closed", "上传会话已结束")
		return
	}
	if sess.ThumbSize <= 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "该上传未声明缩略图")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != sess.ThumbSize {
		writeJSONError(w, http.StatusBadRequest, "bad_thumb", "缩略图大小不正确")
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, sess.ThumbSize+1))
	if err != nil || int64(len(data)) != sess.ThumbSize || int64(len(data)) > MaxThumbSize {
		writeJSONError(w, http.StatusBadRequest, "bad_thumb", "缩略图数据不正确")
		return
	}
	mime, okThumb := sniffThumbImage(data)
	if !okThumb {
		writeJSONError(w, http.StatusBadRequest, "bad_thumb", "缩略图格式不支持")
		return
	}
	if err := os.WriteFile(sess.ThumbPath, data, 0o600); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "保存缩略图失败")
		return
	}
	sess.ThumbUploaded = true
	sess.ThumbMime = mime
	sess.UpdatedAt = nowMs()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUploadComplete(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := canSend(p); err != nil {
		writeAuthError(w, err)
		return
	}
	id := r.PathValue("id")
	sess := s.uploads.find(id)
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "upload_not_found", "上传会话不存在或已失效")
		return
	}
	if !sess.ownedBy(p) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "无权访问该上传")
		return
	}
	msg, err := s.uploads.Complete(sess, p)
	if err != nil {
		var ae *authError
		if errors.As(err, &ae) {
			writeAuthError(w, ae)
		} else {
			log.Printf("complete upload: %v", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "完成上传失败，请重试")
		}
		return
	}
	s.hub.Broadcast(map[string]any{"type": "message", "message": msg})
	writeJSON(w, http.StatusOK, map[string]any{"message": msg})
}

func (m *UploadManager) Complete(sess *UploadSession, p *Participant) (MessageDTO, error) {
	sess.mu.Lock()
	if sess.State != "active" {
		sess.mu.Unlock()
		return MessageDTO{}, &authError{http.StatusConflict, "upload_closed", "上传会话已结束"}
	}
	if sess.ReceivedCount != sess.TotalChunks {
		sess.mu.Unlock()
		return MessageDTO{}, &authError{http.StatusConflict, "upload_incomplete", "上传尚未完成，缺少分片"}
	}
	if sess.File != nil {
		_ = sess.File.Close()
		sess.File = nil
	}
	mainPath := sess.MainPath
	// Determine real file type from magic bytes. Only raster images declared as image stay inline-previewable.
	safeMime, isSafeImage := sniffSafeImage(mainPath)
	finalKind := "file"
	finalMime := "application/octet-stream"
	hasThumb := false
	if sess.Kind == "image" && isSafeImage {
		finalKind = "image"
		finalMime = safeMime
		if sess.ThumbUploaded && fileExists(sess.ThumbPath) {
			if tf, err := os.Open(sess.ThumbPath); err == nil {
				head := make([]byte, 16)
				n, _ := io.ReadFull(tf, head)
				_ = tf.Close()
				if _, ok := sniffThumbImage(head[:n]); ok {
					hasThumb = true
				}
			}
		}
	}

	rs, err := m.s.store.GetSettings()
	if err != nil {
		m.cleanupLocked(sess)
		sess.State = "canceled"
		sess.mu.Unlock()
		m.delete(sess.ID)
		return MessageDTO{}, err
	}
	fileID := randomHex(16)
	finalPath := filepath.Join(m.filesDir, fileID)
	thumbFinal := filepath.Join(m.thumbsDir, fileID)
	if err := os.Rename(mainPath, finalPath); err != nil {
		m.cleanupLocked(sess)
		sess.State = "canceled"
		sess.mu.Unlock()
		m.delete(sess.ID)
		return MessageDTO{}, fmt.Errorf("move uploaded file: %w", err)
	}
	if hasThumb {
		if err := os.Rename(sess.ThumbPath, thumbFinal); err != nil {
			hasThumb = false
		}
	}
	// Any unused thumbnail temp file is removed.
	_ = os.Remove(sess.ThumbPath)

	var expiresAt *int64
	if rs.FileTTLSeconds > 0 {
		t := nowMs() + rs.FileTTLSeconds*1000
		expiresAt = &t
	}
	senderType, senderID, senderName := p.Type, p.ID, p.Nickname
	if senderType == "host" {
		senderID = "host"
		senderName = "房主"
	}
	msg, err := m.s.store.InsertFileAndMessage(NewFileParams{
		ID:           fileID,
		Kind:         finalKind,
		OriginalName: sess.Name,
		Mime:         finalMime,
		Size:         sess.Size,
		HasThumb:     hasThumb,
		UploaderType: senderType,
		UploaderID:   senderID,
		UploaderName: senderName,
		ExpiresAt:    expiresAt,
		SenderType:   senderType,
		SenderID:     senderID,
		SenderName:   senderName,
	})
	if err != nil {
		_ = os.Remove(finalPath)
		_ = os.Remove(thumbFinal)
		m.cleanupLocked(sess)
		sess.State = "canceled"
		sess.mu.Unlock()
		m.delete(sess.ID)
		return MessageDTO{}, fmt.Errorf("insert file/message: %w", err)
	}
	sess.State = "done"
	sess.mu.Unlock()
	m.delete(sess.ID)
	return msg, nil
}

func (s *Server) handleUploadCancel(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	sess := s.uploads.find(id)
	if sess == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if !sess.ownedBy(p) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "无权操作该上传")
		return
	}
	s.uploads.cancel(sess)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (m *UploadManager) cancel(sess *UploadSession) {
	sess.mu.Lock()
	if sess.State == "active" {
		sess.State = "canceled"
		m.cleanupLocked(sess)
	}
	sess.mu.Unlock()
	m.delete(sess.ID)
}

// cancelSessions cancels matching active sessions. It is called on kick/mute and server close.
func (m *UploadManager) cancelSessions(match func(s *UploadSession) bool) {
	m.mu.Lock()
	var targets []*UploadSession
	for _, sess := range m.sessions {
		if match(sess) {
			targets = append(targets, sess)
		}
	}
	m.mu.Unlock()
	for _, sess := range targets {
		m.cancel(sess)
	}
}

func (m *UploadManager) CancelByOwner(ownerType, ownerID string) {
	m.cancelSessions(func(s *UploadSession) bool {
		return s.OwnerTyp == ownerType && s.OwnerID == ownerID
	})
}

func (m *UploadManager) CleanupStale(now int64) {
	cutoff := now - UploadSessionTTL.Milliseconds()
	m.mu.Lock()
	var stale []*UploadSession
	for _, sess := range m.sessions {
		sess.mu.Lock()
		if sess.State == "active" && sess.UpdatedAt < cutoff {
			stale = append(stale, sess)
		}
		sess.mu.Unlock()
	}
	m.mu.Unlock()
	for _, sess := range stale {
		log.Printf("cancel stale upload %s (%s)", sess.ID, sess.Name)
		m.cancel(sess)
	}
}

func (m *UploadManager) Close() {
	m.cancelSessions(func(s *UploadSession) bool { return true })
}
