package trigger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Target identifies a persisted session and its routing preferences.
type Target struct{ SessionID, WorkDir, SessionDir, Provider, Model, Mode string }

func (t Target) filename() string {
	return fmt.Sprintf("events-%x.json", sha256.Sum256([]byte(t.SessionID+"\x00"+t.WorkDir+"\x00"+t.SessionDir)))
}

type delivery struct{ ID, JobID, Source, Name, Prompt string }

func (d delivery) event(t Target) (Event, error) {
	return readyEvent(d.ID, t.SessionID, t.WorkDir, d.Source, d.Name, d.Prompt)
}

const snapshotVersion = 2

type snapshot struct {
	Version int
	Target  Target
	Jobs    []Pending
	Ready   []delivery
}

const maxSnapshot = 16 << 20

type durableState struct {
	path    string
	target  Target
	wake    func(Target)
	started bool
	Ready   []delivery
}

func (d *durableState) popLast() {
	n := len(d.Ready) - 1
	d.Ready[n] = delivery{}
	d.Ready = d.Ready[:n]
}

func NewDurable(dir string, target Target, wake func(Target)) *Scheduler {
	s := NewScheduler(target.WorkDir, nil)
	s.durable = &durableState{path: filepath.Join(dir, target.filename()), target: target, wake: wake, started: true}
	return s
}

func (s *Scheduler) unlockAndWake(needed bool) {
	if !needed {
		s.mu.Unlock()
		return
	}
	d := s.durable
	target, wake := d.target, d.wake
	s.mu.Unlock()
	if wake != nil {
		wake(target)
	}
}
func (s *Scheduler) Target() Target {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.durable == nil {
		return Target{WorkDir: s.dir}
	}
	return s.durable.target
}
func (s *Scheduler) UpdateTarget(t Target) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.durable
	if s.closed || d == nil {
		return fmt.Errorf("no durable scheduler")
	}
	old := d.target
	if old == t {
		return nil
	}
	if old.SessionID != t.SessionID || old.WorkDir != t.WorkDir || old.SessionDir != t.SessionDir {
		return fmt.Errorf("cannot change scheduler identity")
	}
	d.target = t
	if err := s.save(); err != nil {
		d.target = old
		return err
	}
	return nil
}
func (s *Scheduler) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobs) > 0 || s.durable != nil && len(s.durable.Ready) > 0
}
func (s *Scheduler) Peek() (Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.durable
	if d == nil || len(d.Ready) == 0 {
		return Event{}, false
	}
	event, err := d.Ready[0].event(d.target)
	return event, err == nil
}

// Take commits removal before the host can start a turn. A stale claim or
// storage error leaves the queue intact and must not start a model call.
func (s *Scheduler) Take(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.durable
	if d == nil || s.closed || len(d.Ready) == 0 || d.Ready[0].ID != id {
		return fmt.Errorf("event is no longer at the front of the queue")
	}
	old := d.Ready
	d.Ready = old[1:]
	if err := s.save(); err != nil {
		d.Ready = old
		return err
	}
	old[0] = delivery{}
	return nil
}
func (s *Scheduler) Start() {
	s.mu.Lock()
	d := s.durable
	if s.closed || d == nil || d.started {
		s.mu.Unlock()
		return
	}
	d.started = true
	for _, j := range s.jobs {
		j.timer = time.AfterFunc(time.Until(j.Due), func() { s.fire(j) })
	}
	s.unlockAndWake(len(d.Ready) > 0)
}

// save commits the timers and their deliveries as one snapshot under s.mu.
func (s *Scheduler) save() error {
	d := s.durable
	if d == nil {
		return nil
	}
	if d.target.SessionID == "" || d.target.WorkDir == "" {
		return fmt.Errorf("session id and work directory are required")
	}
	if len(s.jobs) == 0 && len(d.Ready) == 0 {
		err := os.Remove(d.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	snap := snapshot{Version: snapshotVersion, Target: d.target, Ready: d.Ready}
	for _, j := range s.jobs {
		p := j.Pending
		p.Running = false
		p.LastError = ""
		snap.Jobs = append(snap.Jobs, p)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if len(data) > maxSnapshot {
		return fmt.Errorf("scheduler snapshot too large")
	}
	dir := filepath.Dir(d.path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".events-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), d.path)
}

// Restore is deliberately inert. Register all owners before calling Start so
// that an overdue timer cannot deliver into a half-initialized backend.
func Restore(dir string, wake func(Target)) ([]*Scheduler, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Scheduler
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, "events-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		snap, err := readSnapshot(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("restore %s: %w", name, err)
		}
		// Older schedules used named commands and different timing fields.
		// Never reinterpret them as paths or immediate one-shot events.
		if snap.Version != snapshotVersion {
			continue
		}
		s := NewDurable(dir, snap.Target, wake)
		s.durable.started = false
		s.durable.Ready = snap.Ready
		for _, p := range snap.Jobs {
			_, repeat, err := timing(p.Cron, time.Now())
			if err != nil {
				return nil, fmt.Errorf("restore cron %s: %w", name, err)
			}
			s.jobs[p.ID] = &job{Pending: p, repeat: repeat}
		}
		if s.Active() {
			out = append(out, s)
		}
	}
	return out, nil
}
func readSnapshot(path string) (snap snapshot, err error) {
	f, err := os.Open(path)
	if err != nil {
		return snap, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSnapshot+1))
	if err != nil {
		return snap, err
	}
	if len(b) > maxSnapshot {
		return snap, fmt.Errorf("scheduler snapshot too large")
	}
	if err = json.Unmarshal(b, &snap); err != nil {
		return snap, err
	}
	if snap.Version != snapshotVersion {
		return snap, nil
	}
	if snap.Target.filename() != filepath.Base(path) || snap.Target.SessionID == "" || snap.Target.WorkDir == "" || len(snap.Ready) > 64 || len(snap.Jobs) > 64 {
		return snap, fmt.Errorf("invalid scheduler snapshot")
	}
	seen := map[string]bool{}
	for _, p := range snap.Jobs {
		if p.ID == "" || seen[p.ID] || p.Due.IsZero() || p.Running || p.Spec.validate(p.Source) != nil {
			return snap, fmt.Errorf("invalid pending event")
		}
		if digest, err := hex.DecodeString(p.CheckDigest); err != nil || p.Check != "" && len(digest) != sha256.Size || p.Check == "" && len(digest) != 0 {
			return snap, fmt.Errorf("invalid script digest")
		}
		seen[p.ID] = true
	}
	for _, d := range snap.Ready {
		if d.ID == "" || seen[d.ID] || d.JobID == "" {
			return snap, fmt.Errorf("invalid queued event")
		}
		seen[d.ID] = true
		if _, err := d.event(snap.Target); err != nil {
			return snap, err
		}
	}
	return snap, nil
}
