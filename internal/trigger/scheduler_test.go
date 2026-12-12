package trigger

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

func TestSchedulerDueOrderAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		got := make(chan string, 8)
		s := NewScheduler("", func(_, name, _ string) error { got <- name; return nil })
		defer s.Close()
		ctx := WithScheduler(t.Context(), s)
		add := func(spec Spec) string {
			t.Helper()
			id, err := Schedule(ctx, "custom", spec)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		add(Spec{Name: "later", Prompt: "later", Cron: "@once " + time.Now().Add(4*time.Second).Format(time.RFC3339)})
		repeat := add(Spec{Name: "repeat", Prompt: "repeat", Cron: "@every 1s"})
		add(Spec{Name: "early", Prompt: "go", Cron: "@once 50ms"})
		synctest.Wait()
		if len(got) != 0 {
			t.Fatal(got)
		}
		time.Sleep(2100 * time.Millisecond)
		synctest.Wait()
		if len(got) != 3 || <-got != "early" || <-got != "repeat" || <-got != "repeat" {
			t.Fatal(got)
		}
		if err := Cancel(ctx, repeat); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(got) != 1 || <-got != "later" {
			t.Fatal(got)
		}
		add(Spec{Name: "remove", Prompt: "no", Cron: "@once 1ms"})
		s.Clear()
		time.Sleep(time.Second)
		synctest.Wait()
		if len(got) != 0 {
			t.Fatal(got)
		}
		if err := Emit(WithEvent(ctx, Event{Source: "hook"}), "hook", "loop", "no"); err == nil {
			t.Fatal("recursive event")
		}
		s.Close()
		if err := Emit(ctx, "custom", "closed", "no"); err == nil {
			t.Fatal("event after close")
		}
	})
}
func TestSchedulerCheckRequiresSuccessAndOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash commands")
	}
	got := make(chan string, 4)
	s := NewScheduler(t.TempDir(), func(_, _, prompt string) error { got <- prompt; return nil })
	defer s.Close()
	ctx := WithScheduler(context.Background(), s)
	for name, script := range map[string]string{"empty.sh": "printf '  '", "failure.sh": "echo no && exit 2", "ready.sh": "echo yes"} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Schedule(ctx, "custom", Spec{Name: name, Check: name, Prompt: "report"}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		p, err := List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(p) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(p)
		}
		time.Sleep(time.Millisecond)
	}
	if len(got) != 1 || <-got != "report\nyes" {
		t.Fatal("expected only the successful check to wake the model")
	}
}
