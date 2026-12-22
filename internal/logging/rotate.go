package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// RotatingWriter appends to a file and rotates it when it reaches maxBytes.
// Rotated files are kept as path.1 through path.maxBackups, with path.1 being
// the newest backup. Older backups beyond maxBackups are removed.
type RotatingWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
}

// NewRotatingWriter opens path for append, creating parent directories if
// needed. maxBytes <= 0 disables rotation. maxBackups < 0 is treated as 0.
func NewRotatingWriter(path string, maxBytes int64, maxBackups int) (*RotatingWriter, error) {
	if maxBackups < 0 {
		maxBackups = 0
	}
	w := &RotatingWriter{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *RotatingWriter) open() error {
	if dir := filepath.Dir(w.path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("logging: create log directory: %w", err)
		}
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("logging: open %s: %w", w.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logging: stat %s: %w", w.path, err)
	}
	w.file = f
	w.size = info.Size()
	return nil
}

func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	if w.maxBytes > 0 && w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		rotationErr := w.rotate()
		if w.file == nil {
			if err := w.open(); err != nil {
				if rotationErr != nil {
					return 0, fmt.Errorf("%v; reopen: %w", rotationErr, err)
				}
				return 0, err
			}
		}
		// If rotation failed but the current file handle is still valid, keep
		// writing so log records are not lost.
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *RotatingWriter) rotate() error {
	if w.maxBackups == 0 {
		if err := w.file.Truncate(0); err != nil {
			return fmt.Errorf("logging: truncate %s: %w", w.path, err)
		}
		w.size = 0
		return nil
	}

	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)
	for i := w.maxBackups - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", w.path, i), fmt.Sprintf("%s.%d", w.path, i+1))
	}
	// Rename while the current handle is still open. If the rename fails the
	// old handle remains usable for appending.
	if err := os.Rename(w.path, w.path+".1"); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("logging: rotate %s: %w", w.path, err)
	}
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	return w.open()
}

// Clear truncates the active log and removes rotated backups.
func (w *RotatingWriter) Clear() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file != nil {
		if err := w.file.Truncate(0); err != nil {
			return fmt.Errorf("logging: truncate %s: %w", w.path, err)
		}
		w.size = 0
	} else if err := os.Truncate(w.path, 0); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("logging: truncate %s: %w", w.path, err)
	}
	for i := 1; i <= w.maxBackups; i++ {
		_ = os.Remove(fmt.Sprintf("%s.%d", w.path, i))
	}
	return nil
}

// Close closes the underlying log file.
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
