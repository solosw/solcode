package acp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/solosw/solcode/internal/media"
)

// promptMedia replaces media blocks with @paths so all reads go through attach.Expand.
func promptMedia(block ContentBlock, workDir string) (string, bool) {
	typ := strings.ToLower(strings.TrimSpace(block.Type))
	mime, data, uri := block.MimeType, block.Data, block.URI
	switch typ {
	case "audio", "video", "resource_link":
	case "resource":
		if len(block.Resource) > 0 {
			var r struct{ MimeType, URI, Blob string }
			if err := json.Unmarshal(block.Resource, &r); err != nil {
				return "", false
			}
			if r.MimeType != "" {
				mime = r.MimeType
			}
			if r.URI != "" {
				uri = r.URI
			}
			if r.Blob != "" {
				data = r.Blob
			}
		}
	default:
		return "", false
	}
	uri = strings.TrimSpace(uri)
	prefix, _, _ := strings.Cut(uri, "/")
	if strings.EqualFold(prefix, "data:audio") || strings.EqualFold(prefix, "data:video") {
		header, body, ok := strings.Cut(uri[5:], ",")
		if !ok || !strings.HasSuffix(header, ";base64") {
			return "[failed to attach media: invalid data URI]", true
		}
		mime, data, uri = strings.TrimSuffix(header, ";base64"), body, ""
	}
	mime, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	ext := media.Extension(mime)
	u, err := url.Parse(uri)
	if err == nil && ext == "" && (mime == "" || mime == "application/octet-stream") {
		ext = filepath.Ext(u.Path)
	}
	kind := media.Kind(ext)
	if typ == "audio" || typ == "video" {
		if kind != typ {
			return "[failed to attach " + typ + ": missing or unsupported MIME type]", true
		}
	} else if kind == "" {
		if (data != "" && (mime == "" || mime == "application/octet-stream")) || strings.HasPrefix(mime, "audio/") || strings.HasPrefix(mime, "video/") {
			return "[failed to attach media: unsupported MIME type]", true
		}
		return "", false
	}
	var path string
	if data != "" {
		path, err = writePromptMedia(workDir, ext, data)
		if err != nil {
			return fmt.Sprintf("[failed to attach %s: %v]", kind, err), true
		}
	} else {
		if err != nil || u.Scheme != "file" || u.User != nil || (u.Host != "" && u.Host != "localhost") || !filepath.IsAbs(u.Path) || media.Kind(u.Path) != kind || strings.ContainsAny(u.Path, "\"\n\r") {
			return "[failed to attach " + kind + ": expected base64 data or a local file URI]", true
		}
		path = filepath.FromSlash(u.Path)
	}
	return "@\"" + path + "\"", true
}

func writePromptMedia(workDir, ext, data string) (string, error) {
	data = strings.TrimSpace(data)
	if len(data) > base64.StdEncoding.EncodedLen(media.MaxBytes) {
		return "", fmt.Errorf("media exceeds %d bytes", media.MaxBytes)
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	dir := filepath.Join(".solcode", "acp-uploads")
	if err := root.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, rand.Text()+ext)
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	decoder := base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))
	n, err := io.Copy(f, io.LimitReader(decoder, media.MaxBytes+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil && (n == 0 || n > media.MaxBytes) {
		err = fmt.Errorf("expected 1 to %d bytes", media.MaxBytes)
	}
	if err != nil {
		_ = root.Remove(path)
		return "", err
	}
	return path, nil
}
