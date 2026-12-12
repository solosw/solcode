package trigger

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestHookSchedulesAreHostOwned(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := NewDurable(dir, Target{SessionID: "main", WorkDir: dir}, nil)
		ctx := WithScheduler(t.Context(), s)
		add := func(source, cron string) string {
			t.Helper()
			id, err := Schedule(ctx, source, Spec{Name: "same", Prompt: "go", Cron: cron})
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		hook := add("hook", "@once 1s")
		custom := add("custom", "@once 1h")
		immediate := add("hook", "")
		list, err := List(ctx)
		if err != nil || len(list) != 1 || list[0].ID != custom {
			t.Fatal(list, err)
		}
		if Cancel(ctx, hook) == nil || Cancel(ctx, immediate) == nil {
			t.Fatal("hook cancellation accepted")
		}
		if err := Cancel(ctx, custom); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		s.Close()
		all, err := Restore(dir, nil)
		if err != nil || len(all) != 1 {
			t.Fatal(all, err)
		}
		s = all[0]
		defer s.Close()
		ctx = WithScheduler(t.Context(), s)
		for _, id := range []string{immediate, hook} {
			if Cancel(ctx, id) == nil {
				t.Fatal("queued hook cancellation accepted")
			}
			event, ok := s.Peek()
			if !ok || event.Source != "hook" {
				t.Fatal(event)
			}
			if err := s.Take(event.ID); err != nil {
				t.Fatal(err)
			}
		}
		if s.Active() {
			t.Fatal("unexpected remaining work")
		}
	})
}

func TestDurableRestore(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		target := Target{SessionID: "main", WorkDir: dir, SessionDir: dir}
		s := NewDurable(dir, target, nil)
		ctx := WithScheduler(t.Context(), s)
		if err := Emit(ctx, "hook", "first", "/swarm @read"); err != nil {
			t.Fatal(err)
		}
		first, ok := s.Peek()
		if !ok || !strings.HasPrefix(first.Prompt, "[Automated event.") {
			t.Fatal(first)
		}
		repeat, err := Schedule(ctx, "custom", Spec{Name: "repeat", Prompt: "later", Cron: "@every 1s"})
		if err != nil {
			t.Fatal(err)
		}
		target.Model = "next"
		if err := s.UpdateTarget(target); err != nil {
			t.Fatal(err)
		}
		s.Close()
		time.Sleep(time.Hour)
		var wakes atomic.Int32
		owners, err := Restore(dir, func(got Target) {
			if got != target || !s.Active() {
				t.Error(got)
			}
			wakes.Add(1)
		})
		if err != nil || len(owners) != 1 {
			t.Fatal(owners, err)
		}
		s = owners[0]
		defer s.Close()
		synctest.Wait()
		if wakes.Load() != 0 {
			t.Fatal("woke before Start")
		}
		if e, _ := s.Peek(); e != first {
			t.Fatal(e)
		}
		s.Start()
		s.Start()
		synctest.Wait()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if wakes.Load() != 2 {
			t.Fatal(wakes.Load())
		}
		if s.Take("stale") == nil || s.Take(first.ID) != nil || s.Take(first.ID) == nil {
			t.Fatal("claim mismatch")
		}
		second, ok := s.Peek()
		if !ok || second.Name != "repeat" {
			t.Fatal(second)
		}
		s.Close()
		owners, err = Restore(dir, nil)
		if err != nil || len(owners) != 1 {
			t.Fatal(owners, err)
		}
		s = owners[0]
		defer s.Close()
		if e, _ := s.Peek(); e != second {
			t.Fatal(e)
		}
		if err := Cancel(WithScheduler(t.Context(), s), repeat); err != nil {
			t.Fatal(err)
		}
		if s.Active() {
			t.Fatal("cancel left queued copies")
		}
		if all, err := Restore(dir, nil); err != nil || len(all) != 0 {
			t.Fatal(all, err)
		}
	})
}
func TestDurableIsolationAndFailedTake(t *testing.T) {
	dir := t.TempDir()
	a := Target{SessionID: "main", WorkDir: t.TempDir(), SessionDir: dir}
	b := a
	b.WorkDir = t.TempDir()
	for _, target := range []Target{a, b} {
		s := NewDurable(dir, target, nil)
		if err := Emit(WithScheduler(t.Context(), s), "custom", "event", target.WorkDir); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(s.durable.path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal(info, err)
		}
		if err := s.UpdateTarget(Target{SessionID: "other"}); err == nil {
			t.Fatal("identity changed")
		}
		s.Close()
	}
	all, err := Restore(dir, nil)
	if err != nil || len(all) != 2 {
		t.Fatal(all, err)
	}
	for _, s := range all {
		e, ok := s.Peek()
		if !ok || e.WorkDir != s.Target().WorkDir {
			t.Fatal(e)
		}
		path := s.durable.path
		s.durable.path = dir
		if s.Take(e.ID) == nil {
			t.Fatal("acknowledged failed write")
		}
		if got, _ := s.Peek(); got != e {
			t.Fatal(got)
		}
		s.durable.path = path
		s.Clear()
		s.Close()
	}
	if all, err := Restore(dir, nil); err != nil || len(all) != 0 {
		t.Fatal(all, err)
	}
}
func TestDurableMissingCheck(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		target := Target{SessionID: "main", WorkDir: dir}
		s := NewDurable(dir, target, nil)
		if err := os.WriteFile(filepath.Join(dir, "probe.sh"), []byte("echo secret"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Schedule(WithScheduler(t.Context(), s), "hook", Spec{Name: "check", Check: "probe.sh", Prompt: "no", Cron: "@once 500ms"}); err != nil {
			t.Fatal(err)
		}
		s.Close()
		b, err := os.ReadFile(filepath.Join(dir, target.filename()))
		if err != nil || strings.Contains(string(b), "secret") {
			t.Fatal(string(b), err)
		}
		if err := os.Remove(filepath.Join(dir, "probe.sh")); err != nil {
			t.Fatal(err)
		}
		all, err := Restore(dir, func(Target) { t.Error("missing check delivered") })
		if err != nil || len(all) != 1 {
			t.Fatal(all, err)
		}
		s = all[0]
		defer s.Close()
		s.Start()
		time.Sleep(time.Second)
		synctest.Wait()
		if s.Active() {
			t.Fatal("missing check still active")
		}
	})
}
