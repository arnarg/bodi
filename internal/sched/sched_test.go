package sched

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNextDaily(t *testing.T) {
	loc, _ := time.LoadLocation("Atlantic/Reykjavik")
	j := Job{Name: "x", Daily: "20:30", Run: func(context.Context) error { return nil }}
	before := time.Date(2026, 11, 20, 10, 0, 0, 0, loc)
	if got := j.Next(before, loc); !got.Equal(time.Date(2026, 11, 20, 20, 30, 0, 0, loc)) {
		t.Fatalf("same day: %v", got)
	}
	at := time.Date(2026, 11, 20, 20, 30, 0, 0, loc)
	if got := j.Next(at, loc); !got.Equal(time.Date(2026, 11, 21, 20, 30, 0, 0, loc)) {
		t.Fatalf("at the time → tomorrow: %v", got)
	}
	for _, bad := range []Job{{Name: "a"}, {Name: "b", Every: time.Minute, Daily: "10:00", Run: j.Run}, {Name: "c", Daily: "25:00", Run: j.Run}} {
		if bad.Validate() == nil {
			t.Errorf("%s validated", bad.Name)
		}
	}
}

type memState struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *memState) SetSyncState(_ context.Context, k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	return nil
}

func TestRunRecoversAndRecords(t *testing.T) {
	st := &memState{m: map[string]string{}}
	s := &Scheduler{State: st, Jobs: []Job{
		{Name: "m.panic", Every: time.Hour, Run: func(context.Context) error { panic("boom") }},
		{Name: "m.fail", Every: time.Hour, Run: func(context.Context) error { return errors.New("nope") }},
	}}
	if err := s.RunNow(context.Background(), "m.panic"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("panic err = %v", err)
	}
	_ = s.RunNow(context.Background(), "m.fail")
	if !strings.Contains(st.m["job.m.panic"], `"error":"panic: boom"`) || !strings.Contains(st.m["job.m.fail"], `"error":"nope"`) {
		t.Fatalf("state = %v", st.m)
	}
	if err := s.RunNow(context.Background(), "nope"); err == nil {
		t.Fatal("unknown job ran")
	}
}

func TestQuietJobLogsDoneAtDebug(t *testing.T) {
	var buf bytes.Buffer
	ok := func(context.Context) error { return nil }
	fail := func(context.Context) error { return errors.New("nope") }
	s := &Scheduler{Log: slog.New(slog.NewTextHandler(&buf, nil)), Jobs: []Job{
		{Name: "m.loud", Every: time.Hour, Run: ok},
		{Name: "m.quiet", Every: time.Hour, Quiet: true, Run: ok},
		{Name: "m.quietfail", Every: time.Hour, Quiet: true, Run: fail},
	}}
	for _, j := range s.Jobs {
		_ = s.RunNow(context.Background(), j.Name)
	}
	out := buf.String()
	if !strings.Contains(out, "job=m.loud") {
		t.Errorf("loud job not logged:\n%s", out)
	}
	if strings.Contains(out, "job=m.quiet ") {
		t.Errorf("quiet job logged at Info:\n%s", out)
	}
	if !strings.Contains(out, "job=m.quietfail") {
		t.Errorf("quiet job failure not logged:\n%s", out)
	}
}

func TestLoopRunsAtStartAndOnInterval(t *testing.T) {
	var mu sync.Mutex
	n := 0
	ctx, cancel := context.WithCancel(context.Background())
	s := &Scheduler{Jobs: []Job{{Name: "m.tick", Every: 20 * time.Millisecond, AtStart: true, Run: func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if n++; n == 3 {
			cancel()
		}
		return nil
	}}}}
	done := make(chan struct{})
	go func() { _ = s.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("job did not run 3 times")
	}
}
