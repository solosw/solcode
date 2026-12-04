package session

import (
	"os"
	"runtime"
	"testing"
	"time"
)

func TestLazySnapshotFilesAreReclaimed(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("descriptor directory unavailable")
	}
	count := func() int {
		files, e := os.ReadDir("/dev/fd")
		if e != nil {
			t.Skip(e)
		}
		return len(files)
	}
	store, _, e := loadJSON(t, `{"compression":{"version":1,"sources":[{"ref":"m1","message":null}]}}`)
	if e != nil {
		t.Fatal(e)
	}
	runtime.GC()
	baseline := count()
	for range 100 {
		if _, e := store.Load(t.Context(), "test"); e != nil {
			t.Fatal(e)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.GC()
		if got := count(); got <= baseline+4 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot descriptors retained: baseline %d current %d", baseline, count())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLazyLoadFailureClosesSnapshotImmediately(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("descriptor directory unavailable")
	}
	store, _, _ := loadJSON(t, `{"compression":{"sources":[{"ref":"m1","message":null}],"active":["missing"]}}`)
	files, e := os.ReadDir("/dev/fd")
	if e != nil {
		t.Skip(e)
	}
	baseline := len(files)
	for range 100 {
		if _, e := store.Load(t.Context(), "test"); e == nil {
			t.Fatal("accepted invalid active reference")
		}
	}
	files, e = os.ReadDir("/dev/fd")
	if e != nil {
		t.Fatal(e)
	}
	if len(files) > baseline+2 {
		t.Fatalf("failed loads leaked descriptors: %d -> %d", baseline, len(files))
	}
}
