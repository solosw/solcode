package trigger

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestUntilWakesOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix scripts")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "check.sh"), []byte("if test -f finished; then echo failed; fi\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var wakes []string
	s := NewScheduler(dir, func(_, _, prompt string) error { wakes = append(wakes, prompt); return nil })
	defer s.Close()
	ctx := WithScheduler(t.Context(), s)
	spec := Spec{Name: "build", Cron: "@until 1h", Prompt: "verify"}
	if _, err := Schedule(ctx, "custom", spec); err == nil {
		t.Fatal("missing check accepted")
	}
	spec.Check = "check.sh"
	id, err := Schedule(ctx, "custom", spec)
	if err != nil {
		t.Fatal(err)
	}
	j := s.jobs[id]
	defer j.timer.Stop()
	s.fire(j)
	if len(wakes) != 0 || s.jobs[id] != j {
		t.Fatal("pending check should keep waiting")
	}
	if err := os.WriteFile(filepath.Join(dir, "finished"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.fire(j)
	s.fire(j)
	if len(wakes) != 1 || wakes[0] != "verify\nfailed" || s.jobs[id] != nil {
		t.Fatalf("unexpected deliveries %v", wakes)
	}
}

func TestTiming(t *testing.T) {
	now := time.Date(2026, time.January, 5, 8, 59, 54, 0, time.Local)
	for _, tt := range []struct {
		expr          string
		first, second time.Duration
	}{
		{"", 0, 0}, {"@once 5m", 5 * time.Minute, 0}, {"@every 1500ms", 1500 * time.Millisecond, 1500 * time.Millisecond},
		{"0 9 * * MON-FRI", 6 * time.Second, 24 * time.Hour}, {"*/5 * * * * *", time.Second, 5 * time.Second}, {"*/5 * * * *", 6 * time.Second, 5 * time.Minute},
	} {
		due, repeat, err := timing(tt.expr, now)
		if err != nil || due.Sub(now) != tt.first || (tt.second == 0) != (repeat == nil) {
			t.Errorf("%s: %s %v", tt.expr, due, err)
			continue
		}
		if repeat != nil && repeat.Next(due).Sub(due) != tt.second {
			t.Errorf("%s: second %s", tt.expr, repeat.Next(due))
		}
	}
	for _, expr := range []string{"@once -1m", "@every 0", "@every 500ms", "@once 2027-01-01", "@daily", "TZ=UTC", "* * * *", "* * * * * * *", "60 * * * *", "0 0 31 2 *", "*/0 * * * *", "1,,2 * * * *"} {
		if _, _, err := timing(expr, now); err == nil {
			t.Errorf("accepted %s", expr)
		}
	}
}

func TestScriptPathAndExecution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix scripts")
	}
	dir, outside := t.TempDir(), t.TempDir()
	s := NewScheduler(dir, nil)
	defer s.Close()
	ctx := WithScheduler(t.Context(), s)
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(outside, "other.sh"), "echo outside", 0600)
	write(filepath.Join(dir, "data"), "ok", 0600)
	write(filepath.Join(dir, "txt"), "#!/bin/sh\necho hi", 0600)
	write(filepath.Join(dir, "binary.sh"), "echo hi\x00", 0600)
	write(filepath.Join(dir, "big.sh"), strings.Repeat("x", scriptLimit+1), 0600)
	for name, target := range map[string]string{"link.sh": filepath.Join(outside, "other.sh"), "linked": outside, "internal.sh": "data"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{filepath.Join(outside, "other.sh"), "../other.sh", "folder/../x.sh", "link.sh", "linked/other.sh", "internal.sh", "missing.sh", "txt", "binary.sh", "big.sh", "echo yes", "./x.sh; date", "$(date)", "."} {
		if _, err := Schedule(ctx, "custom", Spec{Name: "test", Check: name, Cron: "@once 1h"}); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	t.Setenv("TEST_CHECK_SECRET", "hidden")
	write(filepath.Join(dir, "probe"), "#!/bin/sh\n[ -z \"$TEST_CHECK_SECRET\" ] && cat data", 0700)
	_, digest, err := readScript(dir, "probe")
	if err != nil {
		t.Fatal(err)
	}
	out, err := runCheck(ctx, dir, "probe", digest)
	if err != nil || out != "ok" {
		t.Fatalf("%q %v", out, err)
	}
	write(filepath.Join(dir, "long.sh"), "printf '%20000s' test", 0600)
	_, digest, err = readScript(dir, "long.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runCheck(ctx, dir, "long.sh", digest); err == nil {
		t.Error("oversized output")
	}
	write(filepath.Join(dir, "sleep.sh"), "sleep 20", 0600)
	_, digest, err = readScript(dir, "sleep.sh")
	if err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := runCheck(limited, dir, "sleep.sh", digest); err == nil || limited.Err() == nil {
		t.Fatal("check ignored deadline")
	}
}

func TestRestoredScriptPinned(t *testing.T) {
	dir := t.TempDir()
	store := t.TempDir()
	target := Target{SessionID: "s", WorkDir: dir}
	name := filepath.Join(dir, "check.sh")
	synctest.Test(t, func(t *testing.T) {
		if err := os.WriteFile(name, []byte("echo ok"), 0600); err != nil {
			t.Fatal(err)
		}
		s := NewDurable(store, target, nil)
		if _, err := Schedule(WithScheduler(t.Context(), s), "custom", Spec{Name: "test", Cron: "@once 5m", Check: "check.sh"}); err != nil {
			t.Fatal(err)
		}
		s.Close()
		time.Sleep(4 * time.Minute)
		if err := os.WriteFile(name, []byte("echo changed"), 0600); err != nil {
			t.Fatal(err)
		}
		restored, err := Restore(store, func(Target) { t.Error("unexpected delivery") })
		if err != nil || len(restored) != 1 {
			t.Fatal(restored, err)
		}
		s = restored[0]
		defer s.Close()
		s.Start()
		time.Sleep(time.Minute)
		synctest.Wait()
		if s.Active() {
			t.Fatal("one-shot delay restarted rather than honoring persisted due time")
		}
	})
}

func TestIgnoreLegacySnapshot(t *testing.T) {
	dir := t.TempDir()
	target := Target{SessionID: "main", WorkDir: dir}
	raw, err := json.Marshal(map[string]any{"Target": target, "Jobs": []any{map[string]any{"name": "old", "Source": "hook", "check": "old.sh", "interval_ms": 1000, "Due": time.Now(), "id": "old"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, target.filename()), raw, 0600); err != nil {
		t.Fatal(err)
	}
	all, err := Restore(dir, nil)
	if err != nil || len(all) != 0 {
		t.Fatal(all, err)
	}
}
