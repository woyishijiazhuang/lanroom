package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	AppVersion           = "0.1.0"
	DefaultPort          = 8787
	ChunkSize            = 8 << 20 // 8 MiB
	MaxThumbSize         = 1 << 20 // 1 MiB
	MaxNicknameRunes     = 24
	MaxMessageRunes      = 2000
	DefaultMaxFileSize   = int64(2) << 30  // 2 GiB
	DefaultTotalStorage  = int64(10) << 30 // 10 GiB
	MaxTotalStorage      = int64(10) << 40 // 10 TiB sanity ceiling
	MinFileSizeLimit     = int64(1) << 20  // 1 MiB
	DefaultFileTTL       = int64(7 * 24 * 3600)
	SyncMessageLimit     = 100
	HistoryPageLimit     = 50
	MaxHistoryPageLimit  = 100
	MaxAnnouncementRunes = 500
	UploadSessionTTL     = 2 * time.Hour
	DiskSafetyMargin     = int64(512) << 20 // keep at least 512 MiB free
)

type RoomSettings struct {
	Name           string
	InviteCode     string
	FileTTLSeconds int64
	MaxFileSize    int64
	TotalStorage   int64
	AdminKey       string
	Announcement   string
}

type RoomDTO struct {
	Name           string `json:"name"`
	FileTTLSeconds int64  `json:"file_ttl_seconds"`
	MaxFileSize    int64  `json:"max_file_size"`
	TotalStorage   int64  `json:"total_storage"`
	Announcement   string `json:"announcement"`
}

func (rs RoomSettings) Public() RoomDTO {
	return RoomDTO{
		Name:           rs.Name,
		FileTTLSeconds: rs.FileTTLSeconds,
		MaxFileSize:    rs.MaxFileSize,
		TotalStorage:   rs.TotalStorage,
		Announcement:   rs.Announcement,
	}
}

type Device struct {
	ID                string
	Nickname          string
	AuthTokenHash     string
	RecoveryTokenHash string
	State             string
	MutedUntil        *int64
	CreatedAt         int64
	LastSeenAt        int64
	LastIP            string
	UserAgent         string
	KickedAt          *int64
}

const (
	DeviceStateActive = "active"
	DeviceStateKicked = "kicked"
)

func (d *Device) SocialNickname() string {
	if d == nil {
		return "未知设备"
	}
	return d.Nickname
}

// muteState returns current effective mute state. A zero muted_until means indefinite mute.
func (d *Device) MutedState(now int64) (bool, *int64) {
	if d == nil || d.MutedUntil == nil {
		return false, nil
	}
	v := *d.MutedUntil
	if v == 0 {
		zero := int64(0)
		return true, &zero
	}
	if v > now {
		vv := v
		return true, &vv
	}
	return false, nil
}

type Participant struct {
	Type       string `json:"type"` // host | device
	ID         string `json:"id"`
	Nickname   string `json:"nickname"`
	Muted      bool   `json:"muted"`
	MutedUntil *int64 `json:"muted_until"`
}

func (p Participant) Key() string { return p.Type + ":" + p.ID }

type DeviceDTO struct {
	ID         string `json:"id"`
	Nickname   string `json:"nickname"`
	Online     bool   `json:"online"`
	Muted      bool   `json:"muted"`
	MutedUntil *int64 `json:"muted_until"`
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	LastIP     string `json:"last_ip"`
	UserAgent  string `json:"user_agent"`
}

type FileDTO struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"` // image | file
	Name         string `json:"name"`
	Mime         string `json:"mime"`
	Size         int64  `json:"size"`
	HasThumb     bool   `json:"has_thumb"`
	UploaderType string `json:"uploader_type"`
	UploaderID   string `json:"uploader_id"`
	UploaderName string `json:"uploader_name"`
	CreatedAt    int64  `json:"created_at"`
	ExpiresAt    *int64 `json:"expires_at"`
	Deleted      bool   `json:"deleted"`
}

type MessageDTO struct {
	Seq         int64    `json:"seq"`
	ID          string   `json:"id"`
	Kind        string   `json:"kind"` // text | image | file
	SenderType  string   `json:"sender_type"`
	SenderID    string   `json:"sender_id"`
	SenderName  string   `json:"sender_name"`
	Text        string   `json:"text"`
	File        *FileDTO `json:"file"`
	CreatedAt   int64    `json:"created_at"`
	Deleted     bool     `json:"deleted"`
	ClientMsgID string   `json:"client_msg_id,omitempty"`
}

type Store struct {
	db   *sql.DB
	path string
}

func OpenStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	dbPath := filepath.Join(dataDir, "lanroom.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// One connection serializes writes, avoids SQLITE_BUSY and keeps the single-room workload simple.
	// File streaming never holds a DB connection.
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("sqlite pragma %s: %w", pragma, err)
		}
	}
	st := &Store{db: db, path: dbPath}
	if err := st.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := st.ensureDefaults(); err != nil {
		db.Close()
		return nil, err
	}
	return st, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS devices (
			id TEXT PRIMARY KEY,
			nickname TEXT NOT NULL,
			auth_token_hash TEXT NOT NULL,
			recovery_token_hash TEXT,
			state TEXT NOT NULL DEFAULT 'active',
			muted_until INTEGER,
			created_at INTEGER NOT NULL,
			last_seen_at INTEGER NOT NULL,
			last_ip TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			kicked_at INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_devices_auth ON devices(auth_token_hash)`,
		`CREATE TABLE IF NOT EXISTS files (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			original_name TEXT NOT NULL,
			mime TEXT NOT NULL,
			size INTEGER NOT NULL,
			has_thumb INTEGER NOT NULL DEFAULT 0,
			uploader_type TEXT NOT NULL,
			uploader_id TEXT NOT NULL,
			uploader_name TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			expires_at INTEGER,
			deleted_at INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_files_active ON files(deleted_at, expires_at)`,
		`CREATE TABLE IF NOT EXISTS messages (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL,
			sender_type TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			sender_name TEXT NOT NULL,
			text TEXT NOT NULL DEFAULT '',
			file_id TEXT,
			client_msg_id TEXT,
			created_at INTEGER NOT NULL,
			deleted_at INTEGER
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_client ON messages(sender_type, sender_id, client_msg_id) WHERE client_msg_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_messages_file ON messages(file_id)`,
		`PRAGMA user_version = 1`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

func (s *Store) ensureDefaults() error {
	defaults := map[string]string{
		"room_name":        "LanRoom 房间",
		"invite_code":      randomToken(9), // 12 url-safe chars
		"file_ttl_seconds": strconv.FormatInt(DefaultFileTTL, 10),
		"max_file_size":    strconv.FormatInt(DefaultMaxFileSize, 10),
		"total_storage":    strconv.FormatInt(DefaultTotalStorage, 10),
		"admin_key":        randomToken(32),
		"announcement":     "",
	}
	for k, v := range defaults {
		if _, err := s.getSetting(k); errors.Is(err, sql.ErrNoRows) {
			if err := s.setSetting(k, v); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) getSetting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return v, err
}

func (s *Store) setSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (s *Store) GetSettings() (RoomSettings, error) {
	var rs RoomSettings
	var err error
	if rs.Name, err = s.getSetting("room_name"); err != nil {
		return rs, err
	}
	if rs.InviteCode, err = s.getSetting("invite_code"); err != nil {
		return rs, err
	}
	if rs.AdminKey, err = s.getSetting("admin_key"); err != nil {
		return rs, err
	}
	v, err := s.getSetting("file_ttl_seconds")
	if err != nil {
		return rs, err
	}
	rs.FileTTLSeconds, err = strconv.ParseInt(v, 10, 64)
	if err != nil {
		return rs, err
	}
	v, err = s.getSetting("max_file_size")
	if err != nil {
		return rs, err
	}
	rs.MaxFileSize, err = strconv.ParseInt(v, 10, 64)
	if err != nil {
		return rs, err
	}
	v, err = s.getSetting("total_storage")
	if err != nil {
		return rs, err
	}
	rs.TotalStorage, err = strconv.ParseInt(v, 10, 64)
	if err != nil {
		return rs, err
	}
	// "announcement" was added after the first release; tolerate missing rows on older databases.
	if rs.Announcement, err = s.getSetting("announcement"); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			rs.Announcement = ""
			err = nil
		} else {
			return rs, err
		}
	}
	return rs, nil
}

// SetAnnouncement stores the pinned room announcement. Empty string clears it.
func (s *Store) SetAnnouncement(text string) error {
	return s.setSetting("announcement", text)
}

func (s *Store) UpdateRoomSettings(name string, ttl, maxFile, total int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range map[string]string{
		"room_name":        name,
		"file_ttl_seconds": strconv.FormatInt(ttl, 10),
		"max_file_size":    strconv.FormatInt(maxFile, 10),
		"total_storage":    strconv.FormatInt(total, 10),
	} {
		if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SetInviteCode(code string) error {
	return s.setSetting("invite_code", code)
}

// ---------- devices ----------

const deviceCols = `id, nickname, auth_token_hash, COALESCE(recovery_token_hash,''), state, muted_until, created_at, last_seen_at, last_ip, user_agent, kicked_at`

func scanDevice(sc interface{ Scan(...any) error }) (*Device, error) {
	var d Device
	var muted, kicked sql.NullInt64
	err := sc.Scan(&d.ID, &d.Nickname, &d.AuthTokenHash, &d.RecoveryTokenHash, &d.State,
		&muted, &d.CreatedAt, &d.LastSeenAt, &d.LastIP, &d.UserAgent, &kicked)
	if err != nil {
		return nil, err
	}
	if muted.Valid {
		v := muted.Int64
		d.MutedUntil = &v
	}
	if kicked.Valid {
		v := kicked.Int64
		d.KickedAt = &v
	}
	return &d, nil
}

func (s *Store) CreateDevice(nickname, authHash, recoveryHash, ip, ua string) (*Device, error) {
	now := nowMs()
	d := &Device{
		ID:                randomHex(16),
		Nickname:          nickname,
		AuthTokenHash:     authHash,
		RecoveryTokenHash: recoveryHash,
		State:             DeviceStateActive,
		CreatedAt:         now,
		LastSeenAt:        now,
		LastIP:            ip,
		UserAgent:         ua,
	}
	_, err := s.db.Exec(`INSERT INTO devices(id, nickname, auth_token_hash, recovery_token_hash, state, muted_until, created_at, last_seen_at, last_ip, user_agent, kicked_at)
		VALUES(?,?,?,?,?,NULL,?,?,?,?,NULL)`,
		d.ID, d.Nickname, d.AuthTokenHash, d.RecoveryTokenHash, d.State, d.CreatedAt, d.LastSeenAt, d.LastIP, d.UserAgent)
	if err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) GetDeviceByAuthHash(hash string) (*Device, error) {
	row := s.db.QueryRow(`SELECT `+deviceCols+` FROM devices WHERE auth_token_hash = ?`, hash)
	d, err := scanDevice(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

func (s *Store) GetDeviceByID(id string) (*Device, error) {
	row := s.db.QueryRow(`SELECT `+deviceCols+` FROM devices WHERE id = ?`, id)
	d, err := scanDevice(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

func (s *Store) ListActiveDevices() ([]*Device, error) {
	rows, err := s.db.Query(`SELECT ` + deviceCols + ` FROM devices WHERE state = 'active' ORDER BY last_seen_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) RenameDevice(id, nickname string) error {
	_, err := s.db.Exec(`UPDATE devices SET nickname = ? WHERE id = ? AND state = 'active'`, nickname, id)
	return err
}

func (s *Store) SetDeviceMuted(id string, mutedUntil *int64) error {
	_, err := s.db.Exec(`UPDATE devices SET muted_until = ? WHERE id = ? AND state = 'active'`, nullInt64(mutedUntil), id)
	return err
}

func (s *Store) TouchDevice(id, ip string) error {
	_, err := s.db.Exec(`UPDATE devices SET last_seen_at = ?, last_ip = ? WHERE id = ? AND state = 'active'`, nowMs(), ip, id)
	return err
}

// RecoverDevice rotates both tokens after verifying the old recovery hash atomically.
func (s *Store) RecoverDeviceTokens(id, oldRecoveryHash, newAuthHash, newRecoveryHash, ip string) (bool, error) {
	res, err := s.db.Exec(`UPDATE devices SET auth_token_hash = ?, recovery_token_hash = ?, last_seen_at = ?, last_ip = ?
		WHERE id = ? AND state = 'active' AND recovery_token_hash = ?`,
		newAuthHash, newRecoveryHash, nowMs(), ip, id, oldRecoveryHash)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) TouchDeviceSeen(id string) error {
	_, err := s.db.Exec(`UPDATE devices SET last_seen_at = ? WHERE id = ? AND state = 'active'`, nowMs(), id)
	return err
}

func (s *Store) KickDevice(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE devices SET state = 'kicked', kicked_at = ?, recovery_token_hash = NULL WHERE id = ? AND state = 'active'`, nowMs(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func nullInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---------- files & messages ----------

const fileCols = `id, kind, original_name, mime, size, has_thumb, uploader_type, uploader_id, uploader_name, created_at, expires_at, deleted_at`

func scanFile(sc interface{ Scan(...any) error }) (*FileDTO, error) {
	var f FileDTO
	var hasThumb int
	var expires, deleted sql.NullInt64
	err := sc.Scan(&f.ID, &f.Kind, &f.Name, &f.Mime, &f.Size, &hasThumb, &f.UploaderType, &f.UploaderID, &f.UploaderName, &f.CreatedAt, &expires, &deleted)
	if err != nil {
		return nil, err
	}
	f.HasThumb = hasThumb != 0
	if expires.Valid {
		v := expires.Int64
		f.ExpiresAt = &v
	}
	now := nowMs()
	f.Deleted = deleted.Valid || (f.ExpiresAt != nil && *f.ExpiresAt <= now)
	return &f, nil
}

const messageSelect = `SELECT m.seq, m.id, m.kind, m.sender_type, m.sender_id, m.sender_name, m.text, m.client_msg_id, m.created_at, m.deleted_at,
	f.id, f.kind, f.original_name, f.mime, f.size, f.has_thumb, f.uploader_type, f.uploader_id, f.uploader_name, f.created_at, f.expires_at, f.deleted_at
	FROM messages m LEFT JOIN files f ON f.id = m.file_id`

type rowScanner interface {
	Scan(...any) error
}

func scanMessage(sc rowScanner) (MessageDTO, error) {
	var m MessageDTO
	var clientMsg sql.NullString
	var msgDeleted sql.NullInt64
	var fID, fKind, fName, fMime, fUpType, fUpID, fUpName sql.NullString
	var fSize sql.NullInt64
	var fHasThumb sql.NullInt64
	var fCreated, fExpires, fDeleted sql.NullInt64
	err := sc.Scan(&m.Seq, &m.ID, &m.Kind, &m.SenderType, &m.SenderID, &m.SenderName, &m.Text, &clientMsg, &m.CreatedAt, &msgDeleted,
		&fID, &fKind, &fName, &fMime, &fSize, &fHasThumb, &fUpType, &fUpID, &fUpName, &fCreated, &fExpires, &fDeleted)
	if err != nil {
		return m, err
	}
	if clientMsg.Valid {
		m.ClientMsgID = clientMsg.String
	}
	if msgDeleted.Valid {
		// Tombstone: never leak text/file metadata of a deleted message.
		m.Deleted = true
		m.Text = ""
		m.File = nil
		return m, nil
	}
	if fID.Valid {
		f := &FileDTO{
			ID:           fID.String,
			Kind:         fKind.String,
			Name:         fName.String,
			Mime:         fMime.String,
			Size:         fSize.Int64,
			HasThumb:     fHasThumb.Int64 != 0,
			UploaderType: fUpType.String,
			UploaderID:   fUpID.String,
			UploaderName: fUpName.String,
			CreatedAt:    fCreated.Int64,
		}
		if fExpires.Valid {
			v := fExpires.Int64
			f.ExpiresAt = &v
		}
		f.Deleted = fDeleted.Valid || (f.ExpiresAt != nil && *f.ExpiresAt <= nowMs())
		m.File = f
	}
	return m, nil
}

type textSender struct {
	Type     string
	ID       string
	Nickname string
}

func (s *Store) InsertTextMessage(sender textSender, clientMsgID, text string) (MessageDTO, bool, error) {
	clientMsgID = strings.TrimSpace(clientMsgID)
	if clientMsgID != "" {
		existing, err := s.findMessageByClientID(sender.Type, sender.ID, clientMsgID)
		if err != nil {
			return MessageDTO{}, false, err
		}
		if existing != nil {
			return *existing, false, nil
		}
	}
	now := nowMs()
	id := randomHex(12)
	var clientVal any
	if clientMsgID != "" {
		clientVal = clientMsgID
	}
	res, err := s.db.Exec(`INSERT INTO messages(id, kind, sender_type, sender_id, sender_name, text, file_id, client_msg_id, created_at, deleted_at)
		VALUES(?, 'text', ?, ?, ?, ?, NULL, ?, ?, NULL)`, id, sender.Type, sender.ID, sender.Nickname, text, clientVal, now)
	if err != nil {
		// A concurrent duplicate client_msg_id (unlikely with one DB conn) should be idempotent.
		if clientMsgID != "" {
			if existing, e2 := s.findMessageByClientID(sender.Type, sender.ID, clientMsgID); e2 == nil && existing != nil {
				return *existing, false, nil
			}
		}
		return MessageDTO{}, false, err
	}
	seq, _ := res.LastInsertId()
	msg, err := s.GetMessageBySeq(seq)
	if err != nil {
		return MessageDTO{}, false, err
	}
	return msg, true, nil
}

func (s *Store) findMessageByClientID(senderType, senderID, clientMsgID string) (*MessageDTO, error) {
	row := s.db.QueryRow(messageSelect+` WHERE m.sender_type = ? AND m.sender_id = ? AND m.client_msg_id = ?`, senderType, senderID, clientMsgID)
	m, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *Store) GetMessageBySeq(seq int64) (MessageDTO, error) {
	row := s.db.QueryRow(messageSelect+` WHERE m.seq = ?`, seq)
	return scanMessage(row)
}

func (s *Store) ListRecentMessages(limit int) ([]MessageDTO, bool, error) {
	rows, err := s.db.Query(messageSelect+` ORDER BY m.seq DESC LIMIT ?`, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	msgs, err := collectMessages(rows, limit)
	if err != nil {
		return nil, false, err
	}
	return msgs, len(msgs) == limit, nil // caller only needs list sorted ascending
}

// ListMessagesBefore returns up to limit messages older than beforeSeq (or latest when beforeSeq <= 0),
// sorted ascending, plus whether even older messages exist.
func (s *Store) ListMessagesBefore(beforeSeq int64, limit int) ([]MessageDTO, bool, error) {
	var rows *sql.Rows
	var err error
	if beforeSeq > 0 {
		rows, err = s.db.Query(messageSelect+` WHERE m.seq < ? ORDER BY m.seq DESC LIMIT ?`, beforeSeq, limit+1)
	} else {
		rows, err = s.db.Query(messageSelect+` ORDER BY m.seq DESC LIMIT ?`, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	desc := make([]MessageDTO, 0, limit)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, false, err
		}
		desc = append(desc, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	// reverse to ascending seq order
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, hasMore, nil
}

func collectMessages(rows *sql.Rows, limit int) ([]MessageDTO, error) {
	var desc []MessageDTO
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		desc = append(desc, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if limit > 0 && len(desc) > limit {
		desc = desc[:limit]
	}
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, nil
}

func (s *Store) GetMessagesByFileID(fileID string) ([]MessageDTO, error) {
	rows, err := s.db.Query(messageSelect+` WHERE m.file_id = ? ORDER BY m.seq ASC`, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageDTO
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkMessageDeleted soft-deletes a message. If it was a file message the file is marked deleted too.
// Returns the fresh tombstone and the fileID (if any) that should be removed from disk.
func (s *Store) MarkMessageDeleted(seq int64, now int64) (MessageDTO, string, error) {
	var fileID sql.NullString
	var existingDeleted sql.NullInt64
	err := s.db.QueryRow(`SELECT file_id, deleted_at FROM messages WHERE seq = ?`, seq).Scan(&fileID, &existingDeleted)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageDTO{}, "", sql.ErrNoRows
	}
	if err != nil {
		return MessageDTO{}, "", err
	}
	if fileID.Valid && fileID.String != "" {
		if _, err := s.db.Exec(`UPDATE files SET deleted_at = COALESCE(deleted_at, ?) WHERE id = ?`, now, fileID.String); err != nil {
			return MessageDTO{}, "", err
		}
	}
	if _, err := s.db.Exec(`UPDATE messages SET deleted_at = COALESCE(deleted_at, ?) WHERE seq = ?`, now, seq); err != nil {
		return MessageDTO{}, "", err
	}
	msg, err := s.GetMessageBySeq(seq)
	if err != nil {
		return MessageDTO{}, "", err
	}
	return msg, fileID.String, nil
}

func (s *Store) DeleteAllMessages() error {
	_, err := s.db.Exec(`DELETE FROM messages`)
	return err
}

type NewFileParams struct {
	ID           string
	Kind         string
	OriginalName string
	Mime         string
	Size         int64
	HasThumb     bool
	UploaderType string
	UploaderID   string
	UploaderName string
	ExpiresAt    *int64
	SenderType   string
	SenderID     string
	SenderName   string
}

// InsertFileAndMessage atomically records the file and its chat message.
func (s *Store) InsertFileAndMessage(p NewFileParams) (MessageDTO, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return MessageDTO{}, err
	}
	defer tx.Rollback()
	now := nowMs()
	hasThumb := 0
	if p.HasThumb {
		hasThumb = 1
	}
	if _, err := tx.Exec(`INSERT INTO files(id, kind, original_name, mime, size, has_thumb, uploader_type, uploader_id, uploader_name, created_at, expires_at, deleted_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,NULL)`,
		p.ID, p.Kind, p.OriginalName, p.Mime, p.Size, hasThumb, p.UploaderType, p.UploaderID, p.UploaderName, now, nullInt64(p.ExpiresAt)); err != nil {
		return MessageDTO{}, err
	}
	msgID := randomHex(12)
	res, err := tx.Exec(`INSERT INTO messages(id, kind, sender_type, sender_id, sender_name, text, file_id, client_msg_id, created_at, deleted_at)
		VALUES(?,?,?,?,?,'',?,NULL,?,NULL)`, msgID, p.Kind, p.SenderType, p.SenderID, p.SenderName, p.ID, now)
	if err != nil {
		return MessageDTO{}, err
	}
	if err := tx.Commit(); err != nil {
		return MessageDTO{}, err
	}
	seq, _ := res.LastInsertId()
	return s.GetMessageBySeq(seq)
}

func (s *Store) GetFileByID(id string) (*FileDTO, error) {
	row := s.db.QueryRow(`SELECT `+fileCols+` FROM files WHERE id = ?`, id)
	f, err := scanFile(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return f, err
}

func (s *Store) ListActiveFiles() ([]FileDTO, error) {
	rows, err := s.db.Query(`SELECT ` + fileCols + ` FROM files WHERE deleted_at IS NULL ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FileDTO{}
	now := nowMs()
	for rows.Next() {
		var f FileDTO
		var hasThumb int
		var expires, deleted sql.NullInt64
		if err := rows.Scan(&f.ID, &f.Kind, &f.Name, &f.Mime, &f.Size, &hasThumb, &f.UploaderType, &f.UploaderID, &f.UploaderName, &f.CreatedAt, &expires, &deleted); err != nil {
			return nil, err
		}
		f.HasThumb = hasThumb != 0
		if expires.Valid {
			v := expires.Int64
			f.ExpiresAt = &v
		}
		// Hide files whose expiry has already passed; the cleanup ticker is about to remove them.
		if f.ExpiresAt != nil && *f.ExpiresAt <= now {
			continue
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) UsedStorage() (count int, bytes int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM files WHERE deleted_at IS NULL`).Scan(&count, &bytes)
	return
}

// ExpireDueFiles marks all active files whose expires_at <= now as deleted and returns their IDs.
func (s *Store) ExpireDueFiles(now int64) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM files WHERE deleted_at IS NULL AND expires_at IS NOT NULL AND expires_at <= ?`, now)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(`UPDATE files SET deleted_at = ? WHERE deleted_at IS NULL AND expires_at IS NOT NULL AND expires_at <= ?`, now, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// MarkFileDeleted marks an active file deleted. It returns whether a row changed.
func (s *Store) MarkFileDeleted(id string, now int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE files SET deleted_at = COALESCE(deleted_at, ?) WHERE id = ?`, now, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClearActiveFiles marks every non-deleted file deleted and returns their IDs.
func (s *Store) ClearActiveFiles(now int64) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM files WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if _, err := tx.Exec(`UPDATE files SET deleted_at = ? WHERE deleted_at IS NULL`, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}
