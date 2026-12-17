package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ErrAlreadyRunning reports that another qwg-agent instance holds agent.lock.
var ErrAlreadyRunning = errors.New("server: another qwg-agent instance is already running")

// InstanceLock holds an exclusive advisory flock(2) on agent.lock.
type InstanceLock struct {
	file *os.File
}

// AcquireInstanceLock opens lockPath (0o600) and acquires a non-blocking exclusive flock(2).
// Returns ErrAlreadyRunning on EWOULDBLOCK without touching sockets or SQLite.
func AcquireInstanceLock(lockPath string) (*InstanceLock, error) {
	if lockPath == "" {
		return nil, errors.New("server: lock path must not be empty")
	}
	dir := filepath.Dir(filepath.Clean(lockPath))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("server: create lock directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Clean(lockPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("server: open lock file: %w", err)
	}
	if err := os.Chmod(f.Name(), 0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("server: chmod lock file: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("server: flock %s: %w", lockPath, err)
	}
	return &InstanceLock{file: f}, nil
}

// Close releases the flock and closes the underlying file descriptor.
func (l *InstanceLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return f.Close()
}
