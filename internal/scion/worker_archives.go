package scion

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/session"
)

// Both native peers use the host-owned private directory. Only opaque tokens
// cross the protocol; a worker cannot ask the host to open an arbitrary path.
// Unix receivers unlink each snapshot after opening its immutable inode.
// Windows retains the inline protocol because open archives cannot be unlinked.
type workerArchives struct {
	dir    string
	sender string
}

func (p *WorkerPeer) configureArchives(frame WorkerFrame, outgoing bool) error {
	if frame.Init == nil || frame.Init.ArchiveDir == "" || runtime.GOOS == "windows" {
		return nil
	}
	dir := frame.Init.ArchiveDir
	sender := "worker"
	if outgoing {
		sender = "host"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.archives != nil {
		if p.archives.dir != dir || p.archives.sender != sender {
			return fmt.Errorf("worker archive configuration cannot change")
		}
		return nil
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("worker archive directory must be absolute")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("worker archive directory must be private")
	}
	p.archives = &workerArchives{dir: dir, sender: sender}
	return nil
}

func (p *WorkerPeer) archiveTransport() *workerArchives {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.archives
}

// Copy the mutable frame containers; snapshots owned by the caller stay intact.
func archiveStateSlots(frame *WorkerFrame) map[string]**contextcompression.State {
	slots := make(map[string]**contextcompression.State)
	if frame.Init != nil {
		init := *frame.Init
		frame.Init = &init
		slots["init-snapshot"] = &init.Snapshot.Compression
		slots["init-parent"] = &init.ParentContext.Compression
	}
	if frame.Checkpoint != nil {
		checkpoint := *frame.Checkpoint
		frame.Checkpoint = &checkpoint
		slots["checkpoint"] = &checkpoint.Compression
	}
	if frame.Tool != nil {
		invocation := *frame.Tool
		frame.Tool = &invocation
		slots["tool-parent"] = &invocation.Context.ParentContext.Compression
	}
	return slots
}

func (a *workerArchives) externalize(ctx context.Context, frame WorkerFrame) (WorkerFrame, error) {
	if len(frame.Archives) != 0 {
		return WorkerFrame{}, fmt.Errorf("archive references are transport-owned")
	}
	store := session.NewFileStore(a.dir)
	slots := archiveStateSlots(&frame)
	for name, state := range slots {
		if *state == nil || len((*state).Sources) == 0 {
			continue
		}
		token := a.sender + "-" + name + "-" + rand.Text()
		snapshot := &session.Session{Metadata: session.Metadata{ID: session.SessionID(token)}, Compression: *state}
		if err := store.Save(ctx, snapshot); err != nil {
			return WorkerFrame{}, fmt.Errorf("write worker archive: %w", err)
		}
		if frame.Archives == nil {
			frame.Archives = make(map[string]string)
		}
		frame.Archives[name] = token
		*state = nil
	}
	return frame, nil
}

func (a *workerArchives) hydrate(ctx context.Context, frame *WorkerFrame) error {
	store := session.NewFileStore(a.dir)
	slots := archiveStateSlots(frame)
	sender := "worker"
	if a.sender == "worker" {
		sender = "host"
	}
	for name, token := range frame.Archives {
		state, ok := slots[name]
		prefix := sender + "-" + name + "-"
		suffix := strings.TrimPrefix(token, prefix)
		valid := strings.HasPrefix(token, prefix) && len(suffix) == 26
		for _, c := range suffix {
			valid = valid && (c >= 'A' && c <= 'Z' || c >= '2' && c <= '7')
		}
		if !ok || *state != nil || !valid {
			return fmt.Errorf("invalid worker archive reference")
		}
		info, err := os.Lstat(filepath.Join(a.dir, token+".json"))
		if err != nil {
			return fmt.Errorf("stat worker archive: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("worker archive must be a regular file")
		}
		snapshot, err := store.Load(ctx, session.SessionID(token))
		if err != nil {
			return fmt.Errorf("read worker archive: %w", err)
		}
		if snapshot.Compression == nil {
			return fmt.Errorf("missing worker archive state")
		}
		if err := store.Delete(ctx, session.SessionID(token)); err != nil {
			return fmt.Errorf("release worker archive: %w", err)
		}
		*state = snapshot.Compression
	}
	frame.Archives = nil
	return nil
}
