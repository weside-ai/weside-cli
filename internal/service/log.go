//go:build linux || darwin

package service

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"time"
)

const (
	logSize = 1 << 20
	maxLine = 4 << 10
)

// logFile is service.log: what the service and its children say, line by line. A
// full one becomes the one older file.
type logFile struct {
	mu   sync.Mutex
	path string
	size int64
	file *os.File
	echo io.Writer // the terminal `run` was started in, or nil
}

func (l *logFile) older() string { return l.path + ".1" }

func (l *logFile) line(who, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := time.Now().UTC().Format(time.RFC3339) + " " + who + ": " + text + "\n"
	if l.echo != nil {
		_, _ = io.WriteString(l.echo, line)
	}
	if l.file != nil && l.size+int64(len(line)) > logSize {
		_ = l.file.Close()
		l.file = nil
		_ = os.Rename(l.path, l.older())
	}
	if l.file == nil {
		file, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return // a full disk ends no carrier
		}
		l.file, l.size = file, 0
		if info, err := file.Stat(); err == nil {
			l.size = info.Size()
		}
	}
	n, _ := l.file.WriteString(line)
	l.size += int64(n)
}

func (l *logFile) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// lines writes a child's output into the log.
type lines struct {
	log *logFile
	who string
	buf []byte
}

func (w *lines) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 && len(w.buf) < maxLine {
			return len(p), nil
		}
		if i < 0 || i > maxLine {
			i = maxLine
			w.log.line(w.who, string(w.buf[:i]))
			w.buf = w.buf[i:]
			continue
		}
		w.log.line(w.who, string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
}

// flush writes what the child did not end with a line break.
func (w *lines) flush() {
	if len(w.buf) > 0 {
		w.log.line(w.who, string(w.buf))
		w.buf = nil
	}
}

// Log returns what the service and its children said, oldest first.
func (s *Service) Log() ([]byte, error) {
	var all []byte
	l := s.logFile()
	for _, path := range []string{l.older(), l.path} {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		all = append(all, data...)
	}
	return all, nil
}

func (s *Service) logFile() *logFile { return &logFile{path: s.file("service.log")} }
