// Package media stores small, opaque attachment references across worker processes.
package media

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const MaxBytes = 32 << 20
const prefix = "[solcode-media:v1:"

type Ref struct {
	Kind, Path, MIME, SHA256 string
	Size                     int64
}

var types = map[string]string{
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".m4a": "audio/mp4", ".aac": "audio/aac", ".flac": "audio/flac", ".ogg": "audio/ogg", ".opus": "audio/opus",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".mkv": "video/x-matroska", ".avi": "video/x-msvideo",
}

func Kind(path string) string {
	k, _, _ := strings.Cut(types[strings.ToLower(filepath.Ext(path))], "/")
	return k
}
func Extension(mime string) string {
	m, _, _ := strings.Cut(strings.ToLower(mime), ";")
	m = strings.TrimSpace(m)
	switch m {
	case "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/mp3":
		return ".mp3"
	case "audio/x-m4a":
		return ".m4a"
	case "audio/x-flac":
		return ".flac"
	}
	for ext, t := range types {
		if m == t {
			return ext
		}
	}
	return ""
}
func matches(ext string, b []byte) bool {
	if len(b) < 12 {
		return false
	}
	h := string(b[:4])
	switch ext {
	case ".wav":
		return h == "RIFF" && string(b[8:12]) == "WAVE"
	case ".avi":
		return h == "RIFF" && string(b[8:12]) == "AVI "
	case ".mp3":
		return h[:3] == "ID3" || b[0] == 255 && b[1]&0xe0 == 0xe0
	case ".aac":
		return h[:3] == "ID3" || b[0] == 255 && b[1]&0xf6 == 0xf0
	case ".flac":
		return h == "fLaC"
	case ".ogg", ".opus":
		return h == "OggS"
	case ".webm", ".mkv":
		return h == "\x1a\x45\xdf\xa3"
	case ".mp4", ".mov", ".m4a":
		return string(b[4:8]) == "ftyp"
	}
	return false
}
func inspect(path string) (*os.File, Ref, error) {
	var ref Ref
	ext := strings.ToLower(filepath.Ext(path))
	info, err := os.Stat(path)
	if err != nil {
		return nil, ref, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxBytes || info.Size() == 0 {
		return nil, ref, fmt.Errorf("media must be a non-empty regular file up to 32 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ref, err
	}
	var head [12]byte
	if _, err = f.ReadAt(head[:], 0); err != nil || !matches(ext, head[:]) {
		f.Close()
		return nil, ref, fmt.Errorf("invalid %s media header", ext)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, MaxBytes+1))
	if err != nil || n != info.Size() {
		f.Close()
		return nil, ref, fmt.Errorf("media changed during read")
	}
	if _, err = f.Seek(0, 0); err != nil {
		f.Close()
		return nil, ref, err
	}
	return f, Ref{Kind: Kind(path), Path: path, MIME: types[ext], Size: n, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

// Only random IDs can select a previously registered attachment. Never interpret
// model text, project files or tool output as an arbitrary local path.
func directory() (string, error) {
	base, err := os.UserCacheDir()
	return filepath.Join(base, "solcode", "media-refs"), err
}
func New(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	f, ref, err := inspect(p)
	if err != nil {
		return "", err
	}
	f.Close()
	dir, err := directory()
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	id := rand.Text()
	data, err := json.Marshal(ref)
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(dir, id), data, 0600); err != nil {
		return "", err
	}
	return prefix + id + "]", nil
}
func Parse(text string) (Ref, bool) {
	var r Ref
	id, ok := strings.CutPrefix(strings.TrimSpace(text), prefix)
	if !ok || !strings.HasSuffix(id, "]") {
		return r, false
	}
	id = id[:len(id)-1]
	if len(id) < 26 || len(id) > 64 || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		return r, false
	}
	dir, err := directory()
	if err != nil {
		return r, false
	}
	b, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || json.Unmarshal(b, &r) != nil || r.Size <= 0 || r.Size > MaxBytes || r.Kind == "" || r.Kind != Kind(r.Path) {
		return Ref{}, false
	}
	return r, true
}
func Open(ref Ref) (*os.File, error) {
	f, current, err := inspect(ref.Path)
	if err != nil {
		return nil, err
	}
	if current != ref {
		f.Close()
		return nil, fmt.Errorf("media changed, attach the file again")
	}
	return f, nil
}
func Read(ref Ref) ([]byte, error) {
	f, err := Open(ref)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, ref.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != ref.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != ref.SHA256 {
		return nil, fmt.Errorf("media changed during read")
	}
	return data, nil
}
func Allowed(kind, model, baseURL, format string) bool {
	if kind != "audio" && kind != "video" {
		return false
	}
	m := strings.ToLower(filepath.Base(model))
	switch format {
	case "responses":
		return strings.HasPrefix(m, "gpt-6.3-astra")
	case "openai":
		if kind == "audio" && (strings.HasPrefix(m, "gpt-audio") || strings.HasPrefix(m, "gpt-4o-audio") || strings.HasPrefix(m, "gpt-4o-mini-audio")) {
			return true
		}
		u, err := url.Parse(baseURL)
		return err == nil && u.Hostname() != "" && !strings.EqualFold(u.Hostname(), "api.openai.com") && (strings.HasPrefix(m, "gemini-2.5-pro") || strings.HasPrefix(m, "gemini-2.5-flash"))
	}
	return false
}
