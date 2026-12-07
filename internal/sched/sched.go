// Package sched runs module jobs on an interval or at a daily wall-clock
// time in the household timezone. Each job runs on its own goroutine;
// runs of one job never overlap, panics are recovered, and the last
// outcome is stored under sync_state key "job.<name>".
package sched

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
)

// Job is one scheduled task. Exactly one of Every and Daily is set.
type Job struct {
	Name    string        // "<module>.<job>"
	Every   time.Duration // run every interval
	Daily   string        // "HH:MM", household timezone
	AtStart bool          // also run once right away
	Quiet   bool          // log successful runs at Debug: the job logs its own work
	Run     func(ctx context.Context) error
}

// Validate checks the schedule.
func (j Job) Validate() error {
	switch {
	case j.Run == nil:
		return fmt.Errorf("job %s: no Run func", j.Name)
	case (j.Every > 0) == (j.Daily != ""):
		return fmt.Errorf("job %s: set exactly one of Every and Daily", j.Name)
	case j.Daily != "":
		if _, err := time.Parse("15:04", j.Daily); err != nil {
			return fmt.Errorf("job %s: daily %q: want HH:MM", j.Name, j.Daily)
		}
	}
	return nil
}

// Next is the first run time strictly after now.
func (j Job) Next(now time.Time, loc *time.Location) time.Time {
	if j.Every > 0 {
		return now.Add(j.Every)
	}
	hm, _ := time.Parse("15:04", j.Daily)
	l := now.In(loc)
	t := time.Date(l.Year(), l.Month(), l.Day(), hm.Hour(), hm.Minute(), 0, 0, loc)
	if !t.After(l) {
		t = time.Date(l.Year(), l.Month(), l.Day()+1, hm.Hour(), hm.Minute(), 0, 0, loc)
	}
	return t
}

// StateStore persists last outcomes.
type StateStore interface {
	SetSyncState(ctx context.Context, key, value string) error
}

// Outcome is stored after every run.
type Outcome struct {
	At    time.Time `json:"at"`
	TookS float64   `json:"took_s"`
	Error string    `json:"error,omitempty"`
}

// Scheduler runs jobs.
type Scheduler struct {
	Jobs     []Job
	Location *time.Location
	State    StateStore
	Log      *slog.Logger

	locks sync.Map // job name → *sync.Mutex
}

// Run starts every job and blocks until ctx ends.
func (s *Scheduler) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, j := range s.Jobs {
		wg.Add(1)
		go func() { defer wg.Done(); s.loop(ctx, j) }()
	}
	wg.Wait()
	return nil
}

func (s *Scheduler) loop(ctx context.Context, j Job) {
	if j.AtStart {
		_ = s.run(ctx, j)
	}
	for {
		next := j.Next(time.Now(), s.loc())
		s.log().Debug("sched: next run", "job", j.Name, "at", next)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
			_ = s.run(ctx, j)
		}
	}
}

// RunNow runs one job by name, waiting for a run already in progress.
func (s *Scheduler) RunNow(ctx context.Context, name string) error {
	for _, j := range s.Jobs {
		if j.Name == name {
			return s.run(ctx, j)
		}
	}
	return fmt.Errorf("no job named %q", name)
}

func (s *Scheduler) run(ctx context.Context, j Job) (err error) {
	mu, _ := s.locks.LoadOrStore(j.Name, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	start := time.Now()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
			s.log().Error("sched: job panicked", "job", j.Name, "panic", p, "stack", string(debug.Stack()))
		}
		out := Outcome{At: start, TookS: time.Since(start).Seconds()}
		if err != nil {
			out.Error = err.Error()
			if ctx.Err() == nil {
				s.log().Error("sched: job failed", "job", j.Name, "err", err)
			}
		} else {
			lvl := slog.LevelInfo
			if j.Quiet {
				lvl = slog.LevelDebug
			}
			s.log().Log(ctx, lvl, "sched: job done", "job", j.Name, "took", time.Since(start).Round(time.Millisecond))
		}
		if s.State != nil {
			b, _ := json.Marshal(out)
			if serr := s.State.SetSyncState(context.WithoutCancel(ctx), "job."+j.Name, string(b)); serr != nil {
				s.log().Error("sched: store outcome", "job", j.Name, "err", serr)
			}
		}
	}()
	return j.Run(ctx)
}

func (s *Scheduler) loc() *time.Location {
	if s.Location != nil {
		return s.Location
	}
	return time.Local
}

func (s *Scheduler) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}
