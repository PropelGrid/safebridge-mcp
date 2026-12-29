package mcp2026

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	taskPollMs   = 1000
	maxLiveTasks = 1000
	maxTaskBytes = 64 << 20 // finished results kept, all together
)

// task is one long upstream call. Tasks live in this process only, so another replica does not know them.
type task struct {
	id      string
	status  string // working, completed, cancelled
	created time.Time
	updated time.Time
	result  json.RawMessage    // as sent, because decoded maps take many times the memory
	cancel  context.CancelFunc // nil when the call must not be interrupted
	note    string
}

type taskStore struct {
	mu    sync.Mutex
	tasks map[string]*task
	bytes int
	ttl   time.Duration // from creation, and longer than any call can take, so a working task never expires
	now   func() time.Time
}

func newTaskStore(ttl time.Duration) *taskStore {
	return &taskStore{tasks: map[string]*task{}, ttl: ttl, now: time.Now}
}

func (s *taskStore) create(cancel context.CancelFunc) (map[string]any, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, t := range s.tasks {
		if now.Sub(t.created) > s.ttl {
			s.drop(id)
		}
	}
	if len(s.tasks) >= maxLiveTasks {
		return nil, "", errors.New("too many tasks are running")
	}
	t := &task{id: rand.Text(), status: "working", created: now, updated: now, cancel: cancel}
	s.tasks[t.id] = t
	return s.view(t), t.id, nil
}

func (s *taskStore) finish(id string, result map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil || t.status != "working" {
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		raw, _ = json.Marshal(toolError("the result could not be stored"))
	}
	for s.bytes > 0 && s.bytes+len(raw) > maxTaskBytes { // make room: the oldest finished task goes first
		oldest := ""
		for id, o := range s.tasks {
			if len(o.result) > 0 && (oldest == "" || o.updated.Before(s.tasks[oldest].updated)) {
				oldest = id
			}
		}
		s.drop(oldest)
	}
	t.status, t.result, t.updated = "completed", raw, s.now()
	s.bytes += len(raw)
}

func (s *taskStore) drop(id string) {
	s.bytes -= len(s.tasks[id].result)
	delete(s.tasks, id)
}

func (s *taskStore) get(id string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil || s.now().Sub(t.created) > s.ttl {
		return nil, false
	}
	return s.view(t), true
}

// requestCancel stops a read. A write already sent upstream runs to completion so its outcome is known.
func (s *taskStore) requestCancel(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil || s.now().Sub(t.created) > s.ttl {
		return false
	}
	if t.status != "working" {
		return true
	}
	if t.cancel == nil {
		t.note = "This write cannot be cancelled. It is running to completion so that its outcome is known."
		return true
	}
	t.cancel()
	t.status, t.updated = "cancelled", s.now()
	return true
}

func (s *taskStore) view(t *task) map[string]any {
	v := map[string]any{
		"taskId":         t.id,
		"status":         t.status,
		"createdAt":      t.created.UTC().Format(time.RFC3339Nano),
		"lastUpdatedAt":  t.updated.UTC().Format(time.RFC3339Nano),
		"ttlMs":          s.ttl.Milliseconds(),
		"pollIntervalMs": taskPollMs,
	}
	if t.note != "" && t.status == "working" {
		v["statusMessage"] = t.note
	}
	if t.status == "completed" {
		v["result"] = t.result
	}
	return v
}
