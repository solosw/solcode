package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBackgroundFinishedJobReleasesContext(t *testing.T) {
	jobs := NewBackgroundJobs(2)
	released := make(chan struct{}, 1)
	func() {
		payload := new([1 << 20]byte)
		runtime.SetFinalizer(payload, func(*[1 << 20]byte) { released <- struct{}{} })
		type contextKey struct{}
		ctx := context.WithValue(context.Background(), contextKey{}, payload)
		id := jobs.StartWithContext(ctx, "context owner", "", time.Minute, func(ctx context.Context, _, _ *safeBuffer) (int, error) {
			if ctx.Value(contextKey{}) == nil {
				return 1, errors.New("missing context value")
			}
			return 0, nil
		})
		if _, err := jobs.Wait(t.Context(), id, time.Second); err != nil {
			t.Fatal(err)
		}
	}()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		runtime.GC()
		select {
		case <-released:
			runtime.KeepAlive(jobs)
			return
		case <-deadline.C:
			runtime.KeepAlive(jobs)
			t.Fatal("completed background job retained its parent context")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestBackgroundFinishedRetentionBehindRunningJob(t *testing.T) {
	jobs := NewBackgroundJobs(2)
	release := make(chan struct{})
	first := jobs.Start("running", "", time.Minute, func(context.Context, *safeBuffer, *safeBuffer) (int, error) { <-release; return 0, nil })
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	for range 8 {
		id := jobs.Start("finished", "", time.Minute, func(context.Context, *safeBuffer, *safeBuffer) (int, error) { return 0, nil })
		if _, err := jobs.Wait(t.Context(), id, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(jobs.List()); got != 3 {
		t.Errorf("running plus retained finished jobs = %d, want 3", got)
	}
	jobs.mu.Lock()
	firstJob := jobs.jobs[first]
	jobs.mu.Unlock()
	close(release)
	select {
	case <-firstJob.done:
	case <-time.After(time.Second):
		t.Fatal("first job did not finish")
	}
	if got := len(jobs.List()); got != 2 {
		t.Errorf("finished retention after final completion = %d, want 2", got)
	}
}

func TestSafeBufferSpillsAndPreservesPreview(t *testing.T) {
	for _, chunkSize := range []int{1, 8192, 65536} {
		s := &safeBuffer{}
		content := strings.Repeat("line with output\n", 10000)
		for at := 0; at < len(content); at += chunkSize {
			p := content[at:min(at+chunkSize, len(content))]
			if n, err := s.Write([]byte(p)); n != len(p) || err != nil {
				t.Fatalf("write: %d %v", n, err)
			}
			if s.b.Len() > MaxOutputLength || len(s.tail) > MaxOutputLength/2 {
				t.Fatal("unbounded preview")
			}
		}
		if err := s.close(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.remove)
		if got := s.String(); got != TruncateOutput(content, MaxOutputLength) {
			t.Fatalf("preview differs for chunk %d", chunkSize)
		}
		raw, err := os.ReadFile(s.outputPath())
		if err != nil || string(raw) != content {
			t.Fatalf("full output lost: %v", err)
		}
		info, err := os.Stat(s.outputPath())
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("output permissions: %v", err)
		}
		if s.file != nil {
			t.Fatal("file remains open")
		}
	}
}

func TestSafeBufferConcurrentSnapshot(t *testing.T) {
	s := &safeBuffer{}
	defer s.remove()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			if _, err := s.Write(bytes.Repeat([]byte("x"), 4096)); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 1000 {
		if len(s.String()) > MaxOutputLength+200 {
			t.Fatal("unbounded snapshot")
		}
		_ = s.outputPath()
	}
	wg.Wait()
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundOutputClosedAndRemovedOnEviction(t *testing.T) {
	jobs := NewBackgroundJobs(1)
	id := jobs.Start("large", "", time.Second, func(_ context.Context, out, errOut *safeBuffer) (int, error) {
		_, a := out.Write(bytes.Repeat([]byte("o"), MaxOutputLength*3))
		_, b := errOut.Write(bytes.Repeat([]byte("e"), MaxOutputLength*2))
		return 0, errors.Join(a, b)
	})
	snap, err := jobs.Wait(t.Context(), id, time.Second)
	if err != nil || snap.Status != JobCompleted {
		t.Fatalf("wait: %#v %v", snap, err)
	}
	if snap.StdoutPath == "" || snap.StderrPath == "" {
		t.Fatal("missing full output paths")
	}
	t.Cleanup(func() { _ = os.Remove(snap.StdoutPath); _ = os.Remove(snap.StderrPath) })
	text := formatJobSnapshot(snap)
	if !strings.Contains(text, snap.StdoutPath) || !strings.Contains(text, snap.StderrPath) {
		t.Fatal("paths not surfaced")
	}
	if jobs.jobs[id].stdout.file != nil || jobs.jobs[id].stderr.file != nil {
		t.Fatal("finished output open")
	}
	next := jobs.Start("next", "", time.Second, func(context.Context, *safeBuffer, *safeBuffer) (int, error) { return 0, nil })
	if _, err := jobs.Wait(t.Context(), next, time.Second); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{snap.StdoutPath, snap.StderrPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file not cleaned: %s %v", path, err)
		}
	}
}

func TestBashForegroundSpilledOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Bash printf")
	}
	input, _ := json.Marshal(BashParams{Command: "printf '%040000d' 0", Timeout: 1000})
	result, err := NewBashTool().Invoke(t.Context(), nil, input)
	if err != nil || result.IsError {
		t.Fatalf("foreground failed: %#v %v", result, err)
	}
	const marker = "\nFull stdout: "
	parts := strings.Split(result.Text, marker)
	if len(parts) != 2 || parts[0] != TruncateOutput(strings.Repeat("0", 40000), MaxOutputLength) {
		t.Fatal("foreground preview or path lost")
	}
	defer os.Remove(parts[1])
	raw, err := os.ReadFile(parts[1])
	if err != nil || len(raw) != 40000 {
		t.Fatalf("foreground output not readable: %v", err)
	}
}

func TestBackgroundCanceledOutputRemainsReadable(t *testing.T) {
	jobs := NewBackgroundJobs(1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	id := jobs.StartWithContext(ctx, "cancel output", "", time.Second, func(ctx context.Context, out, _ *safeBuffer) (int, error) {
		_, err := out.Write(bytes.Repeat([]byte("x"), MaxOutputLength*2))
		close(ready)
		<-ctx.Done()
		return 0, err
	})
	<-ready
	cancel()
	snap, err := jobs.Wait(t.Context(), id, time.Second)
	if err != nil || snap.Status != JobCanceled {
		t.Fatalf("wait canceled: %#v %v", snap, err)
	}
	defer os.Remove(snap.StdoutPath)
	raw, err := os.ReadFile(snap.StdoutPath)
	if err != nil || len(raw) != MaxOutputLength*2 || jobs.jobs[id].stdout.file != nil {
		t.Fatalf("canceled output lost: %v", err)
	}
}

func TestSafeBufferCreateFailure(t *testing.T) {
	missing := t.TempDir() + "/missing"
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, missing)
	}
	s := &safeBuffer{}
	if n, err := s.Write(bytes.Repeat([]byte("x"), MaxOutputLength+1)); n != MaxOutputLength+1 || err != nil {
		t.Fatalf("must drain after spool error: %d %v", n, err)
	}
	if s.close() == nil {
		t.Fatal("storage error not retained")
	}
}

func TestBashOutputStorageFailureDrainsProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Bash printf")
	}
	for _, failure := range []string{"create", "write"} {
		t.Run(failure, func(t *testing.T) {
			var out, errOut safeBuffer
			defer out.remove()
			defer errOut.remove()
			if failure == "write" {
				for _, buffer := range []*safeBuffer{&out, &errOut} {
					if _, err := buffer.Write(bytes.Repeat([]byte("x"), MaxOutputLength+1)); err != nil {
						t.Fatal(err)
					}
					if err := buffer.file.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			missing := t.TempDir() + "/missing"
			for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(key, missing)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			bash := NewBashTool().(*bashTool)
			start := time.Now()
			code, execErr := bash.runCommandTo(ctx, "for ((i=0; i<1024; i++)); do printf '%04096d' 0; printf '%04096d' 0 >&2; done", "", &out, &errOut)
			elapsed := time.Since(start)
			storageErr := closeCommandOutput(&out, &errOut)
			if elapsed >= 3*time.Second || ctx.Err() != nil || execErr != nil || code != 0 {
				t.Fatalf("output failure blocked child: elapsed=%s code=%d err=%v ctx=%v", elapsed, code, execErr, ctx.Err())
			}
			if storageErr == nil || !strings.Contains(storageErr.Error(), "stdout:") || !strings.Contains(storageErr.Error(), "stderr:") {
				t.Fatalf("missing stream storage errors: %v", storageErr)
			}
			if len(out.String()) > MaxOutputLength+200 || len(errOut.String()) > MaxOutputLength+200 {
				t.Fatal("failed output became unbounded")
			}
			if out.outputPath() != "" || errOut.outputPath() != "" {
				t.Fatal("incomplete file advertised as full output")
			}
			result := formatCommandResult(out.String(), errOut.String(), code, storageErr, false)
			if !result.IsError || !strings.Contains(result.Text, "stdout:") || !strings.Contains(result.Text, "stderr:") {
				t.Fatal("storage error not surfaced to caller")
			}
			t.Logf("%s failure: drained both 4 MiB streams in %s", failure, elapsed)
		})
	}
}

func TestBackgroundOutputStorageFailure(t *testing.T) {
	// A failed spool must fail the job even when a runner ignores Write errors.
	s := &safeBuffer{}
	if _, err := s.Write(bytes.Repeat([]byte("x"), MaxOutputLength*2)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.remove)
	if err := s.file.Close(); err != nil {
		t.Fatal(err)
	}
	jobs := NewBackgroundJobs(1)
	id := jobs.Start("failed write", "", time.Second, func(_ context.Context, out, _ *safeBuffer) (int, error) {
		// Transfer the already closed file to simulate an actual output write error.
		out.file, out.path = s.file, s.path
		_, _ = out.Write([]byte("more"))
		return 0, nil
	})
	snap, err := jobs.Wait(t.Context(), id, time.Second)
	if err != nil || snap.Status != JobFailed || !strings.Contains(snap.Error, "store Bash output") {
		t.Fatalf("lost storage error: %#v %v", snap, err)
	}
}
