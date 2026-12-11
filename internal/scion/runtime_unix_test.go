//go:build !windows

package scion

import (
	"errors"
	"sync"
	"syscall"
	"testing"
	"time"

	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestNativeRuntimeCleansDescendantProcesses(t *testing.T) {
	for _, naturalExit := range []bool{false, true} {
		name := "stop"
		if naturalExit {
			name = "leader-exits"
		}
		t.Run(name, func(t *testing.T) {
			rt := testNativeRuntime(t)
			cfg := testRunConfig(t, "with-descendant", "run")
			id, err := rt.Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			conn, _ := rt.Connection(id)
			reply := nativeExchange(t, conn, map[string]any{"op": "descendant"})
			pid := int(reply["child_pid"].(float64))
			if naturalExit {
				_ = nativeExchange(t, conn, map[string]any{"op": "exit"})
			} else if err := rt.Stop(t.Context(), scionruntime.RunRef{ID: id, RunID: "run", StopTimeout: 100 * time.Millisecond}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-conn.Done:
			case <-time.After(5 * time.Second):
				t.Fatal("leader or descendants retained stderr")
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				err := syscall.Kill(pid, 0)
				if errors.Is(err, syscall.ESRCH) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("descendant %d survived worker exit: %v", pid, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestNativeRuntimeNaturalExitCleanupRace(t *testing.T) {
	rt := testNativeRuntime(t)
	cfg := testRunConfig(t, "natural-cleanup", "run")
	for i := 0; i < 20; i++ {
		id, err := rt.Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		conn, _ := rt.Connection(id)
		nativeExchange(t, conn, map[string]any{"op": "exit"})
		ref := scionruntime.RunRef{ID: id, RunID: "run"}
		var stopped sync.WaitGroup
		for j := 0; j < 4; j++ {
			stopped.Go(func() {
				if err := rt.Stop(t.Context(), ref); err != nil {
					t.Error(err)
				}
			})
		}
		stopped.Wait()
		if err := rt.Delete(t.Context(), ref); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeRuntimeReapedGroupCannotSignalAnotherRun(t *testing.T) {
	rt := testNativeRuntime(t)
	cfg := testRunConfig(t, "exited-leader", "run")
	id, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := rt.Connection(id)
	nativeExchange(t, conn, map[string]any{"op": "exit"})
	<-conn.Done
	if err := conn.Wait(); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	reaped := rt.processes[id]
	rt.mu.Unlock()
	other, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	live := rt.processes[other]
	rt.mu.Unlock()
	if nativeGroupHasNoLiveMembers(live.pid) {
		t.Fatal("live process group was mistaken for an exited group")
	}
	// Model PID reuse with an independently running, owned process group.
	reaped.signalMu.Lock()
	reaped.pid = live.pid
	reaped.signalMu.Unlock()
	if err := reaped.signal(false); err != nil {
		t.Fatal(err)
	}
	if err := reaped.signal(true); err != nil {
		t.Fatal(err)
	}
	otherConn, _ := rt.Connection(other)
	nativeExchange(t, otherConn, map[string]any{"op": "alive"})
}
