package main

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
)

const maxTUIProviderEvents = 32

// tuiProviderLog holds recent sanitized provider failures while the TUI owns
// the terminal. The application JSON handler sends one record per write.
type tuiProviderLog struct {
	mu    sync.Mutex
	lines [][]byte
}

func (l *tuiProviderLog) Write(data []byte) (int, error) {
	var record struct {
		Message string `json:"msg"`
		Stage   string `json:"stage"`
	}
	if len(data) > 8<<10 || json.Unmarshal(data, &record) != nil ||
		record.Message != "provider request failed" || record.Stage == "" {
		return len(data), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) == maxTUIProviderEvents {
		copy(l.lines, l.lines[1:])
		l.lines = l.lines[:len(l.lines)-1]
	}
	l.lines = append(l.lines, bytes.Clone(data))
	return len(data), nil
}

func (l *tuiProviderLog) flush(out io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		_, _ = out.Write(line)
	}
	l.lines = nil
}
