package agent

// Ports packages/env/daemon/src/agent/log.rs

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const logLimit = 1024 * 1024

// Logger writes timestamped UTC log lines to stderr (or a configured writer) and optionally to a
// rotating log file (keeping one .1 generation when exceeding 1 MiB).
type Logger struct {
	mu     sync.Mutex
	stderr io.Writer
	path   string
	file   *os.File
	size   int64
}

// NewLogger returns a Logger writing to stderr (or os.Stderr if nil).
func NewLogger(stderr io.Writer) *Logger {
	if stderr == nil {
		stderr = os.Stderr
	}
	return &Logger{stderr: stderr}
}

// Open starts mirroring log lines to path (appending if it exists).
func (l *Logger) Open(path string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	var size int64
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	l.mu.Lock()
	if l.file != nil {
		_ = l.file.Close()
	}
	l.path = path
	l.file = f
	l.size = size
	l.mu.Unlock()
}

// Close closes any open log file.
func (l *Logger) Close() {
	l.mu.Lock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	l.mu.Unlock()
}

// Line writes one timestamped line to stderr and, if open, to the rotating log file.
func (l *Logger) Line(text string) {
	line := FormatTimestamp(NowMS()) + " " + text + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stderr != nil {
		_, _ = io.WriteString(l.stderr, line)
	}
	if l.file == nil {
		return
	}
	if l.size+int64(len(line)) > logLimit {
		_ = l.file.Close()
		backup := l.path + ".1"
		if before, ok := strings.CutSuffix(l.path, ".log"); ok {
			backup = before + ".log.1"
		}
		_ = os.Rename(l.path, backup)
		if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644); err == nil {
			l.file = f
			l.size = 0
		} else {
			l.file = nil
			return
		}
	}
	if _, err := l.file.WriteString(line); err == nil {
		l.size += int64(len(line))
	}
}

// NowMS returns the current UTC Unix timestamp in milliseconds.
func NowMS() uint64 {
	ms := time.Now().UnixMilli()
	if ms < 0 {
		return 0
	}
	return uint64(ms)
}

// FormatTimestamp formats ms since the Unix epoch as RFC 3339 UTC with millisecond precision.
func FormatTimestamp(ms uint64) string {
	sec := int64(ms / 1000) //portlint:allow numbers Unix milliseconds to seconds integer division
	nsec := int64(ms%1000) * int64(time.Millisecond)
	t := time.Unix(sec, nsec).UTC()
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d.%03dZ",
		t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), ms%1000)
}
