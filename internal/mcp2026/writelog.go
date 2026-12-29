package mcp2026

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// WriteLog is the durable record of every write: one JSON line, synced to disk with its snapshot before the write is
// sent, and one after. Without it a dropped connection or a restart would lose the only copy of the old values.
type WriteLog struct {
	mu   sync.Mutex
	file *os.File
}

func OpenWriteLog(path string) (*WriteLog, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // it holds business data
	if err != nil {
		return nil, fmt.Errorf("the write log could not be opened: %w", err)
	}
	return &WriteLog{file: f}, nil
}

func newWriteID() string { return "wr_" + rand.Text() }

func (l *WriteLog) append(event, id string, fields map[string]any) error {
	fields["event"], fields["writeId"], fields["time"] = event, id, time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.file.Write(append(line, '\n')); err != nil {
		return err
	}
	return l.file.Sync()
}

func (l *WriteLog) Close() error { return l.file.Close() }
