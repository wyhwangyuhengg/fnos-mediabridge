package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const maxLogLines = 2000

type Logger struct {
	mu    sync.Mutex
	path  string
	file  *os.File
	lines []string
}

func NewLogger(varDir string) (*Logger, error) {
	if err := os.MkdirAll(filepath.Join(varDir, "logs"), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(varDir, "logs", "app.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}
	return &Logger{path: f.Name(), file: f}, nil
}

func (l *Logger) Printf(format string, args ...interface{}) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > maxLogLines {
		l.lines = append([]string(nil), l.lines[len(l.lines)-maxLogLines:]...)
	}
	fmt.Fprintln(l.file, line)
	_ = l.file.Sync()
	fmt.Println(line)
}

func (l *Logger) Tail(n int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n <= 0 || n > len(l.lines) {
		n = len(l.lines)
	}
	out := make([]string, n)
	copy(out, l.lines[len(l.lines)-n:])
	return out
}

func (l *Logger) Clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = nil
	if l.file != nil {
		_ = l.file.Close()
		l.file, _ = os.OpenFile(l.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	}
}
