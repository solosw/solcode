package tool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultFingerprintMaxFiles caps workdir walks for opaque mutators (Bash).
	DefaultFingerprintMaxFiles = 5000
	// DefaultFingerprintMaxBytes skips individual files larger than this.
	DefaultFingerprintMaxBytes = 1 << 21 // 1 MiB
)

// FingerprintCheckpointTool reports tools that mutate files without declaring
// paths, so checkpoints use before/after content-hash fingerprints.
func FingerprintCheckpointTool(name string) bool {
	switch name {
	case BashToolName:
		return true
	default:
		return false
	}
}

// FingerprintOptions controls workdir fingerprint walks.
type FingerprintOptions struct {
	MaxFiles int
	MaxBytes int64
	// ExcludeDir is the actual checkpoint store directory, when inside workDir.
	ExcludeDir string
	// ContentSink saves before-snapshot bytes instead of retaining Content.
	// It must synchronously consume content to EOF without retaining the reader.
	ContentSink func(path string, content io.Reader) error
	// Unavailable reports paths whose turn-start content could not be scanned.
	// A directory means its descendants are unknown; "." means the walk was capped.
	Unavailable func(path string)
	// Ignored reports intentionally excluded paths; explicit edits capture them separately.
	Ignored func(path string)
}

func (o FingerprintOptions) withDefaults() FingerprintOptions {
	if o.MaxFiles <= 0 {
		o.MaxFiles = DefaultFingerprintMaxFiles
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultFingerprintMaxBytes
	}
	return o
}

// FileFingerprint is one workdir-relative file's content hash.
// Content is populated for before-snapshots so Capture can store turn-start bytes.
type FileFingerprint struct {
	Hash    string
	Content *string
	Exists  bool
}

// FingerprintChange is a path whose hash (or existence) changed.
type FingerprintChange struct {
	Path    string
	Content *string // turn-start / before content; nil means file was absent
}

// HashBytes returns the SHA-256 hex digest of b.
func HashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SnapshotWorkDir walks workDir and fingerprints text-ish files under the caps.
// Keys are slash-separated paths relative to workDir. keepContent controls whether
// file bodies are retained (needed for before-snapshots that feed Capture).
func SnapshotWorkDir(workDir string, opts FingerprintOptions, keepContent bool) (map[string]FileFingerprint, error) {
	workDir = filepath.Clean(strings.TrimSpace(workDir))
	if workDir == "" {
		return nil, nil
	}
	opts = opts.withDefaults()
	out := make(map[string]FileFingerprint)
	var body bytes.Buffer
	var chunk [32 * 1024]byte
	hasher := sha256.New()
	count := 0
	report := func(path string, notify func(string)) {
		if notify != nil {
			rel, err := filepath.Rel(workDir, path)
			if err != nil {
				rel = "."
			}
			notify(filepath.ToSlash(rel))
		}
	}
	unavailable := func(path string) { report(path, opts.Unavailable) }
	ignored := func(path string) { report(path, opts.Ignored) }
	err := filepath.Walk(workDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			unavailable(path)
			return nil
		}
		if info == nil {
			unavailable(path)
			return nil
		}
		if info.IsDir() {
			if path != workDir && (shouldSkipFingerprintDir(path) || opts.ExcludeDir != "" && filepath.Clean(path) == filepath.Clean(opts.ExcludeDir)) {
				ignored(path)
				return filepath.SkipDir
			}
			return nil
		}
		if count >= opts.MaxFiles {
			unavailable(workDir)
			return filepath.SkipAll
		}
		if SkipHiddenPath(path) || shouldSkipFingerprintFile(path, info.Size(), opts.MaxBytes) {
			ignored(path)
			return nil
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			unavailable(workDir)
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || rel == "" || strings.HasPrefix(rel, "../") {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			unavailable(path)
			return nil
		}
		defer file.Close()
		n, err := io.ReadFull(file, chunk[:8000])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			unavailable(path)
			return nil
		}
		if looksBinary(chunk[:n]) {
			ignored(path)
			return nil
		}
		hasher.Reset()
		if keepContent && opts.ContentSink != nil {
			source := fingerprintReader{Reader: io.MultiReader(bytes.NewReader(chunk[:n]), file)}
			sinkErr := opts.ContentSink(rel, io.TeeReader(&source, hasher))
			if source.err != nil {
				unavailable(path)
				return nil
			}
			if sinkErr != nil {
				return sinkErr
			}
		} else {
			_, _ = hasher.Write(chunk[:n])
			if keepContent {
				body.Reset()
				_, _ = body.Write(chunk[:n])
			}
			for {
				n, err = file.Read(chunk[:])
				_, _ = hasher.Write(chunk[:n])
				if keepContent {
					_, _ = body.Write(chunk[:n])
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					unavailable(path)
					return nil
				}
			}
		}
		var sum [sha256.Size]byte
		fp := FileFingerprint{
			Hash:   hex.EncodeToString(hasher.Sum(sum[:0])),
			Exists: true,
		}
		if keepContent && opts.ContentSink == nil {
			text := body.String()
			fp.Content = &text
		}
		out[rel] = fp
		count++
		return nil
	})
	if err != nil && err != filepath.SkipAll {
		return nil, err
	}
	return out, nil
}

// fingerprintReader distinguishes source read failures from sink write failures.
type fingerprintReader struct {
	io.Reader
	err error
}

func (r *fingerprintReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// DiffFingerprints returns Capture payloads for paths whose hash/existence changed.
func DiffFingerprints(before, after map[string]FileFingerprint) []FingerprintChange {
	if before == nil {
		before = map[string]FileFingerprint{}
	}
	if after == nil {
		after = map[string]FileFingerprint{}
	}
	var out []FingerprintChange
	seen := map[string]bool{}
	for path, b := range before {
		seen[path] = true
		a, ok := after[path]
		if !ok || !a.Exists {
			out = append(out, FingerprintChange{Path: path, Content: b.Content})
			continue
		}
		if a.Hash != b.Hash {
			out = append(out, FingerprintChange{Path: path, Content: b.Content})
		}
	}
	for path, a := range after {
		if seen[path] || !a.Exists {
			continue
		}
		out = append(out, FingerprintChange{Path: path, Content: nil})
	}
	return out
}

// FingerprintPathIgnored classifies path-only exclusions without requiring the file
// to exist. Size, content and read failures remain the snapshot's responsibility.
func FingerprintPathIgnored(workDir, path, excludeDir string) bool {
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, path)
	}
	path = filepath.Clean(path)
	if SkipHiddenPath(path) || shouldSkipFingerprintFile(path, 0, DefaultFingerprintMaxBytes) {
		return true
	}
	for dir := filepath.Dir(path); dir != filepath.Clean(workDir); dir = filepath.Dir(dir) {
		if shouldSkipFingerprintDir(dir) || excludeDir != "" && dir == filepath.Clean(excludeDir) {
			return true
		}
		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}
	return false
}

func shouldSkipFingerprintDir(path string) bool {
	if SkipHiddenPath(path) {
		return true
	}
	switch filepath.Base(path) {
	case ".git", "node_modules", "__pycache__", "vendor", "dist", "build", "target", "bin", "obj":
		return true
	default:
		return false
	}
}

func shouldSkipFingerprintFile(path string, size, maxBytes int64) bool {
	if size < 0 || size > maxBytes {
		return true
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".exe", ".dll", ".so", ".dylib", ".a", ".o", ".obj",
		".pyc", ".pyo", ".pyd", ".class", ".jar", ".war",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".bmp",
		".mp3", ".mp4", ".mov", ".avi", ".mkv", ".wav",
		".zip", ".gz", ".bz2", ".xz", ".7z", ".rar", ".tar",
		".pdf", ".woff", ".woff2", ".ttf", ".otf",
		".db", ".sqlite", ".sqlite3":
		return true
	default:
		return false
	}
}

func looksBinary(body []byte) bool {
	n := len(body)
	if n > 8000 {
		n = 8000
	}
	for i := 0; i < n; i++ {
		if body[i] == 0 {
			return true
		}
	}
	return false
}
