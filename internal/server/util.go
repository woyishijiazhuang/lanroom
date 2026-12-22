package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func nowMs() int64 { return time.Now().UnixMilli() }

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return b
}

func randomToken(nBytes int) string {
	return base64.RawURLEncoding.EncodeToString(randomBytes(nBytes))
}

func randomHex(nBytes int) string {
	return hex.EncodeToString(randomBytes(nBytes))
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

const nicknameAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

func randomNickname() string {
	var b strings.Builder
	b.WriteString("访客-")
	n := big.NewInt(int64(len(nicknameAlphabet)))
	for i := 0; i < 4; i++ {
		v, err := rand.Int(rand.Reader, n)
		if err != nil {
			b.WriteByte(nicknameAlphabet[i])
			continue
		}
		b.WriteByte(nicknameAlphabet[v.Int64()])
	}
	return b.String()
}

// sanitizeFilename keeps a display/download-safe base name. It is never used as a disk path.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	var b strings.Builder
	for _, r := range name {
		if r == 0 || r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	out = strings.Trim(out, ".")
	if out == "" || out == "/" {
		out = "file"
	}
	if utf8.RuneCountInString(out) > 180 {
		runes := []rune(out)
		ext := path.Ext(out)
		extRunes := []rune(ext)
		if len(extRunes) > 16 {
			extRunes = nil
		}
		keep := 180 - len(extRunes)
		out = string(runes[:keep]) + string(extRunes)
	}
	return out
}

func cleanNickname(s string) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if utf8.RuneCountInString(s) > 24 {
		runes := []rune(s)
		s = string(runes[:24])
	}
	return s
}

func cleanRoomName(s string) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if utf8.RuneCountInString(s) > 40 {
		runes := []rune(s)
		s = string(runes[:40])
	}
	return s
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func isLoopbackIPString(ip string) bool {
	parsed := net.ParseIP(ip)
	return parsed != nil && parsed.IsLoopback()
}

func isLoopbackRequest(r *http.Request) bool {
	return isLoopbackIPString(remoteIP(r))
}

func hostOnly(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return strings.Trim(hostport, "[]")
	}
	return host
}

func isLoopbackHost(hostport string) bool {
	h := hostOnly(hostport)
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// sameOrigin checks that a browser Origin header (when present) matches the request Host.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// sniffSafeImage returns the canonical MIME type only for raster formats we allow inline.
// SVG, HTML and every other type are deliberately rejected here.
func sniffSafeImage(filePath string) (string, bool) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", false
	}
	defer f.Close()
	head := make([]byte, 16)
	n, _ := io.ReadFull(f, head)
	if n < 12 {
		return "", false
	}
	head = head[:n]
	if n >= 3 && head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF {
		return "image/jpeg", true
	}
	if n >= 8 && string(head[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png", true
	}
	if n >= 6 && (string(head[:6]) == "GIF87a" || string(head[:6]) == "GIF89a") {
		return "image/gif", true
	}
	if n >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP" {
		return "image/webp", true
	}
	return "", false
}

func sniffThumbImage(head []byte) (string, bool) {
	n := len(head)
	if n >= 3 && head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF {
		return "image/jpeg", true
	}
	if n >= 8 && string(head[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png", true
	}
	if n >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP" {
		return "image/webp", true
	}
	return "", false
}

func ensureDir(p string) error { return os.MkdirAll(p, 0o755) }

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func removeIfExists(p string) {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		// best effort; expired/deleted files are also re-checked by cleanup
		_ = err
	}
}

func humanBytes(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n)
	for _, u := range units {
		v /= 1024
		if v < 1024 {
			if v >= 100 {
				return strconv.FormatFloat(v, 'f', 0, 64) + " " + u
			}
			return strconv.FormatFloat(v, 'f', 1, 64) + " " + u
		}
	}
	return strconv.FormatFloat(v/1024, 'f', 1, 64) + " PB"
}

func contextDone(r *http.Request) bool {
	select {
	case <-r.Context().Done():
		return true
	default:
		return false
	}
}

func joinPath(parts ...string) string { return filepath.Join(parts...) }
