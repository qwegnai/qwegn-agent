package server

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const parentPollInterval = 2 * time.Second

// WatchParent monitors controlPipe for EOF (< 1 ms on parent exit/SIGKILL) and polls
// unix.Kill(parentPID, 0) / os.Getppid() every 2 s. Calls onParentExit at most once.
// Callers close controlPipe during shutdown or test teardown so the reader goroutine exits cleanly for goleak.
func WatchParent(ctx context.Context, parentPID int, controlPipe io.Reader, onParentExit func()) {
	var once sync.Once
	trigger := func() {
		once.Do(func() {
			if onParentExit != nil {
				onParentExit()
			}
		})
	}

	pipeEOF := make(chan struct{})
	var pipeDone chan struct{}
	if controlPipe != nil {
		pipeDone = make(chan struct{})
		go func() {
			defer close(pipeDone)
			var buf [64]byte
			for {
				_, err := controlPipe.Read(buf[:])
				if err != nil {
					close(pipeEOF)
					return
				}
			}
		}()
	}

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if parentPID > 0 {
		ticker = time.NewTicker(parentPollInterval)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			waitPipeDone(pipeDone)
			return
		case <-pipeEOF:
			trigger()
			waitPipeDone(pipeDone)
			return
		case <-tickCh:
			if parentExited(parentPID) {
				trigger()
				waitPipeDone(pipeDone)
				return
			}
		}
	}
}

func parentExited(parentPID int) bool {
	if parentPID <= 0 {
		return false
	}
	if err := unix.Kill(parentPID, 0); errors.Is(err, unix.ESRCH) {
		return true
	}
	if ppid := os.Getppid(); ppid != parentPID && ppid == 1 {
		return true
	}
	return false
}

func waitPipeDone(pipeDone chan struct{}) {
	if pipeDone == nil {
		return
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-pipeDone:
	case <-timer.C:
	}
}
