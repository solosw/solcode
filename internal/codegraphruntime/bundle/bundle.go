// Package bundle materializes the pinned native CodeGraph-Rust executable.
// Resolution never installs a runtime or accesses the network.
package bundle

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed release.json assets/* notices/*
var files embed.FS
var installMu sync.Mutex

type release struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Patch   struct {
		Revision string `json:"revision"`
		SHA256   string `json:"sha256"`
	} `json:"patch"`
	Assets map[string]struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
	} `json:"assets"`
}

type payload struct {
	Target       string `json:"target"`
	SHA256       string `json:"sha256"`
	SourceCommit string `json:"sourceCommit"`
	PatchSHA256  string `json:"patchSHA256"`
}

// Build-time provenance and payload are embedded together, not downloaded at runtime.
func validatePayloadMetadata(lock release, target payload) error {
	if target.SourceCommit != lock.Commit || target.PatchSHA256 != lock.Patch.SHA256 || lock.Patch.Revision == "" {
		return fmt.Errorf("CodeGraph embedded source/patch mismatch; rebuild the patched runtime")
	}
	return nil
}

func validatePayload(lock release, target payload, raw []byte) error {
	if err := validatePayloadMetadata(lock, target); err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != target.SHA256 {
		return fmt.Errorf("CodeGraph archive SHA256 mismatch")
	}
	return nil
}

type Runtime struct{ Binary string }

func layout(dir string) (Runtime, error) {
	name := "codegraph"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	r := Runtime{Binary: filepath.Join(dir, name)}
	info, err := os.Lstat(r.Binary)
	if err != nil || !info.Mode().IsRegular() {
		return Runtime{}, fmt.Errorf("CodeGraph native executable missing from %s", dir)
	}
	return r, nil
}

// pruneRuntimeSiblings removes abandoned extraction directories without
// touching installed runtimes that another process may still use.
func pruneRuntimeSiblings(dir string) {
	platformDir := filepath.Dir(dir)
	entries, err := os.ReadDir(platformDir)
	if err != nil {
		return
	}
	keep := filepath.Base(dir)
	for _, entry := range entries {
		if entry.Name() == keep {
			continue
		}
		path := filepath.Join(platformDir, entry.Name())
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".extract-") {
			continue
		}
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(path)
		}
	}
}

func Resolve(ctx context.Context, override, cache string) (Runtime, error) {
	if err := ctx.Err(); err != nil {
		return Runtime{}, err
	}
	if override != "" {
		dir, err := filepath.Abs(override)
		if err != nil {
			return Runtime{}, err
		}
		return layout(dir)
	}
	var target payload
	meta, err := files.ReadFile("assets/target.json")
	if err != nil || json.Unmarshal(meta, &target) != nil || target.Target != runtime.GOOS+"/"+runtime.GOARCH {
		return Runtime{}, fmt.Errorf("CodeGraph embedded platform mismatch")
	}
	var lock release
	meta, _ = files.ReadFile("release.json")
	if err := json.Unmarshal(meta, &lock); err != nil {
		return Runtime{}, err
	}
	asset, ok := lock.Assets[target.Target]
	if !ok {
		return Runtime{}, fmt.Errorf("unsupported CodeGraph platform %s", target.Target)
	}
	if err := validatePayloadMetadata(lock, target); err != nil {
		return Runtime{}, err
	}
	notices, err := files.ReadFile("notices/THIRD_PARTY_NOTICES.txt")
	if err != nil {
		return Runtime{}, fmt.Errorf("CodeGraph notices missing: %w", err)
	}
	noticeHash := sha256.Sum256(notices)
	// The archive digest is generated at build time after source/patch pinning,
	// then embedded with the payload. Official unpatched archives are rejected.
	asset.SHA256 = target.SHA256
	dir := filepath.Join(cache, lock.Version+"-"+lock.Patch.Revision, runtime.GOOS+"-"+runtime.GOARCH, asset.SHA256+"-"+hex.EncodeToString(noticeHash[:8]))
	installMu.Lock()
	defer installMu.Unlock()
	if marker, err := os.ReadFile(filepath.Join(dir, ".complete")); err == nil && string(marker) == asset.SHA256 {
		if r, err := layout(dir); err == nil {
			pruneRuntimeSiblings(dir)
			return r, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return Runtime{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return Runtime{}, err
	}
	archive, err := files.Open("assets/runtime.archive")
	if err != nil {
		return Runtime{}, fmt.Errorf("CodeGraph native runtime not embedded; build with scripts/build-codegraph.sh or configure codegraph.runtime_dir; use Grep/LSP in the meantime")
	}
	defer archive.Close()
	hash := sha256.New()
	archiveReader := io.TeeReader(archive, hash)
	zipped := strings.HasSuffix(asset.Name, ".zip")
	temp, err := os.MkdirTemp(filepath.Dir(dir), ".extract-")
	if err != nil {
		return Runtime{}, err
	}
	defer os.RemoveAll(temp)
	if err := extractReader(ctx, archiveReader, zipped, temp); err != nil {
		return Runtime{}, fmt.Errorf("extract CodeGraph: %w", err)
	}
	if _, err := io.Copy(io.Discard, archiveReader); err != nil {
		return Runtime{}, err
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != target.SHA256 {
		return Runtime{}, fmt.Errorf("CodeGraph archive SHA256 mismatch")
	}
	r, err := layout(temp)
	if err != nil {
		return Runtime{}, err
	}
	if err := os.Chmod(r.Binary, 0755); err != nil {
		return Runtime{}, err
	}
	if err := os.WriteFile(filepath.Join(temp, "THIRD_PARTY_NOTICES.txt"), notices, 0644); err != nil {
		return Runtime{}, err
	}
	if err := os.WriteFile(filepath.Join(temp, ".complete"), []byte(asset.SHA256), 0600); err != nil {
		return Runtime{}, err
	}
	if err := os.Rename(temp, dir); err != nil {
		marker, readErr := os.ReadFile(filepath.Join(dir, ".complete"))
		if readErr != nil || string(marker) != asset.SHA256 {
			return Runtime{}, fmt.Errorf("install CodeGraph runtime: %w", err)
		}
	}
	pruneRuntimeSiblings(dir)
	return layout(dir)
}
