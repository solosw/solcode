package trigger

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

type Spec struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt,omitempty"`
	Cron   string `json:"cron,omitempty"`
	Check  string `json:"check,omitempty"`
}
type Pending struct {
	Spec
	ID          string    `json:"id"`
	Source      string    `json:"source"`
	Due         time.Time `json:"due"`
	Running     bool      `json:"running"`
	LastError   string    `json:"last_error,omitempty"`
	CheckDigest string    `json:"check_sha256,omitempty"`
}
type job struct {
	Pending
	timer  *time.Timer
	repeat cron.Schedule
	cancel context.CancelFunc
}
type Scheduler struct {
	mu      sync.Mutex
	dir     string
	jobs    map[string]*job
	ready   func(string, string, string) error
	closed  bool
	durable *durableState
}

func NewScheduler(dir string, ready func(string, string, string) error) *Scheduler {
	return &Scheduler{dir: dir, ready: ready, jobs: make(map[string]*job)}
}

type schedulerKey struct{}

func WithScheduler(ctx context.Context, s *Scheduler) context.Context {
	return context.WithValue(ctx, schedulerKey{}, s)
}
func scheduler(ctx context.Context) (*Scheduler, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e, ok := Current(ctx); ok && e.Source != "user" {
		return nil, fmt.Errorf("automatic events cannot schedule follow-ups")
	}
	s, _ := ctx.Value(schedulerKey{}).(*Scheduler)
	if s == nil {
		return nil, fmt.Errorf("no event scheduler attached")
	}
	return s, nil
}
func Available(ctx context.Context) bool {
	s, err := scheduler(ctx)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed
}
func List(ctx context.Context) ([]Pending, error) {
	s, err := scheduler(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []Pending
	for _, j := range s.jobs {
		if j.Source == "custom" {
			list = append(list, j.Pending)
		}
	}
	slices.SortFunc(list, func(a, b Pending) int { return a.Due.Compare(b.Due) })
	return list, nil
}
func Emit(ctx context.Context, source, name, prompt string) error {
	_, err := Schedule(ctx, source, Spec{Name: name, Prompt: prompt})
	return err
}
func (spec Spec) validate(source string) error {
	if (source != "hook" && source != "custom") || strings.TrimSpace(spec.Name) == "" || len(spec.Name) > 128 || len(spec.Prompt) > 16384 || strings.TrimSpace(spec.Prompt) == "" && spec.Check == "" {
		return fmt.Errorf("require event name (1–128 bytes) and prompt (1–16384 bytes) or project script")
	}
	if spec.Check == "" && strings.HasPrefix(strings.TrimSpace(spec.Cron), "@until") {
		return fmt.Errorf("@until requires a check script")
	}
	if spec.Check != "" {
		return validatePath(spec.Check)
	}
	return nil
}

// Fractional durations retain their precision. The cron library's Every
// helper instead rounds both the delay and the next firing to whole seconds.
type interval time.Duration

func (d interval) Next(t time.Time) time.Time { return t.Add(time.Duration(d)) }

var calendar = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

func timing(expr string, now time.Time) (time.Time, cron.Schedule, error) {
	if expr == "" {
		return now, nil, nil
	}
	if len(expr) > 512 || strings.Contains(expr, "=") {
		return time.Time{}, nil, fmt.Errorf("expected five cron fields with optional leading seconds, @until, @every or @once")
	}
	fields := strings.Fields(expr)
	if len(fields) == 2 {
		switch fields[0] {
		case "@once":
			if d, err := time.ParseDuration(fields[1]); err == nil && d >= 0 {
				return now.Add(d), nil, nil
			}
			at, err := time.Parse(time.RFC3339, fields[1])
			if err != nil || at.IsZero() || at.Year() > 9999 {
				return time.Time{}, nil, fmt.Errorf("@once requires a nonnegative duration or RFC3339 timestamp")
			}
			return at, nil, nil
		case "@every", "@until":
			d, err := time.ParseDuration(fields[1])
			if err != nil || d < time.Second {
				return time.Time{}, nil, fmt.Errorf("%s requires a duration of at least 1s", fields[0])
			}
			return now.Add(d), interval(d), nil
		}
	}
	for _, field := range fields {
		if strings.HasPrefix(field, ",") || strings.HasSuffix(field, ",") || strings.Contains(field, ",,") || strings.Contains(field, "*-") {
			return time.Time{}, nil, fmt.Errorf("invalid cron field %q", field)
		}
	}
	sched, err := calendar.Parse(expr)
	if err != nil {
		return time.Time{}, nil, err
	}
	due := sched.Next(now)
	if due.IsZero() {
		return time.Time{}, nil, fmt.Errorf("cron schedule has no next occurrence")
	}
	return due, sched, nil
}
func Schedule(ctx context.Context, source string, spec Spec) (string, error) {
	s, err := scheduler(ctx)
	if err != nil {
		return "", err
	}
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Prompt = strings.TrimSpace(spec.Prompt)
	if err := spec.validate(source); err != nil {
		return "", err
	}
	spec.Cron = strings.TrimSpace(spec.Cron)
	due, repeat, err := timing(spec.Cron, time.Now())
	if err != nil {
		return "", err
	}
	var digest string
	if spec.Check != "" {
		_, digest, err = readScript(s.dir, spec.Check)
		if err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	var wake bool
	defer func() { s.unlockAndWake(wake) }()
	if s.closed || ctx.Err() != nil {
		return "", fmt.Errorf("event scheduler detached or cancelled")
	}
	id := rand.Text()
	if spec.Check == "" && repeat == nil && !due.After(time.Now()) {
		if s.durable == nil {
			return id, s.ready(source, spec.Name, spec.Prompt)
		}
		if len(s.durable.Ready) >= 64 {
			return "", fmt.Errorf("session event queue is full")
		}
		s.durable.Ready = append(s.durable.Ready, delivery{ID: id, JobID: id, Source: source, Name: spec.Name, Prompt: spec.Prompt})
		if err := s.save(); err != nil {
			s.durable.popLast()
			return "", err
		}
		wake = true
		return id, nil
	}
	if len(s.jobs) >= 64 {
		return "", fmt.Errorf("session schedule limit reached")
	}
	j := &job{Pending: Pending{Spec: spec, ID: id, Source: source, Due: due, CheckDigest: digest}, repeat: repeat}
	s.jobs[id] = j
	if err := s.save(); err != nil {
		delete(s.jobs, id)
		return "", err
	}
	if s.durable == nil || s.durable.started {
		j.timer = time.AfterFunc(time.Until(due), func() { s.fire(j) })
	}
	return id, nil
}

// Run checks outside the lock. Revalidate identity before delivery so Clear,
// Close or Cancel can invalidate a check even while its process is exiting.
func (s *Scheduler) fire(j *job) {
	s.mu.Lock()
	var wake bool
	defer func() { s.unlockAndWake(wake) }()
	if s.jobs[j.ID] != j {
		return
	}
	prompt := j.Prompt
	var err error
	if j.Check != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		j.cancel = cancel
		j.Running = true
		s.mu.Unlock()
		var out string
		out, err = runCheck(ctx, s.dir, j.Check, j.CheckDigest)
		cancel()
		s.mu.Lock()
		if s.jobs[j.ID] != j {
			return
		}
		j.cancel = nil
		j.Running = false
		if out == "" {
			prompt = ""
		} else {
			prompt = strings.TrimSpace(prompt + "\n" + out)
			if len(prompt) > 16384 {
				err = fmt.Errorf("check output exceeds event limit")
			}
		}
	}
	previous := j.Pending
	if err == nil && prompt != "" {
		if s.durable == nil {
			err = s.ready(j.Source, j.Name, prompt)
		} else {
			if len(s.durable.Ready) >= 64 {
				j.timer.Reset(time.Minute)
				return
			}
			if !slices.ContainsFunc(s.durable.Ready, func(item delivery) bool { return item.JobID == j.ID }) {
				s.durable.Ready = append(s.durable.Ready, delivery{ID: rand.Text(), JobID: j.ID, Name: j.Name, Source: j.Source, Prompt: prompt})
				wake = true
			}
		}
	}
	j.LastError = ""
	if err != nil {
		j.LastError = err.Error()
		log.Printf("session event %q: %v", j.Name, err)
	}
	finished := j.repeat == nil || (strings.HasPrefix(j.Cron, "@until") && err == nil && prompt != "")
	if finished {
		delete(s.jobs, j.ID)
	} else {
		j.Due = j.repeat.Next(time.Now())
	}
	if err := s.save(); err != nil {
		if wake {
			s.durable.popLast()
			wake = false
		}
		j.Pending = previous
		s.jobs[j.ID] = j
		j.LastError = err.Error()
		log.Printf("persist session event: %v", err)
		j.timer.Reset(time.Minute)
		return
	}
	if !finished {
		j.timer.Reset(time.Until(j.Due))
	}
}

func (s *Scheduler) remove(j *job) {
	delete(s.jobs, j.ID)
	if j.timer != nil {
		j.timer.Stop()
	}
	if j.cancel != nil {
		j.cancel()
	}
}
func Cancel(ctx context.Context, id string) error {
	s, err := scheduler(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if s.closed {
		return fmt.Errorf("scheduler closed")
	}
	// The model-facing API cannot inspect or revoke host-owned hooks.
	if j != nil && j.Source != "custom" {
		return fmt.Errorf("unknown pending event %q", id)
	}
	var ready []delivery
	if s.durable != nil {
		ready = s.durable.Ready
		for _, item := range ready {
			if item.JobID == id && item.Source != "custom" {
				return fmt.Errorf("unknown pending event %q", id)
			}
		}
		s.durable.Ready = slices.DeleteFunc(slices.Clone(ready), func(item delivery) bool { return item.JobID == id })
	}
	if j == nil && (s.durable == nil || len(ready) == len(s.durable.Ready)) {
		return fmt.Errorf("unknown pending event %q", id)
	}
	delete(s.jobs, id)
	if err := s.save(); err != nil {
		if j != nil {
			s.jobs[id] = j
		}
		s.durable.Ready = ready
		return err
	}
	if j != nil {
		s.remove(j)
	}
	return nil
}
func (s *Scheduler) clear(closeScheduler bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = closeScheduler
	for _, j := range s.jobs {
		s.remove(j)
	}
	if s.durable != nil {
		s.durable.Ready = nil
	}
	if !closeScheduler {
		if err := s.save(); err != nil {
			log.Printf("clear session events: %v", err)
		}
	}
}
func (s *Scheduler) Clear() { s.clear(false) }
func (s *Scheduler) Close() { s.clear(true) }
