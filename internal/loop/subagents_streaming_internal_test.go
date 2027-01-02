package loop

import (
	"bytes"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/vault"
)

func TestCodeOutputStreamerRollingRedactionAndThrottle(t *testing.T) {
	t.Parallel()

	const secret = "sk-live-supersecret-987654"
	redactor := vault.NewSessionRedactor()
	redactor.RegisterSecret([]byte(secret))

	var emitted []string
	var activities int
	s := &codeOutputStreamer{
		minInterval: 250 * time.Millisecond,
		redactor:    redactor,
		onActivity:  func() { activities++ },
		emit: func(tail string) {
			emitted = append(emitted, tail)
		},
	}

	s.OnOutput("stdout", []byte("start token="+secret+"\n"))
	if len(emitted) != 1 {
		t.Fatalf("expected immediate first emit, got %d", len(emitted))
	}
	if strings.Contains(emitted[0], secret) {
		t.Fatalf("secret leaked in live output tail: %q", emitted[0])
	}
	if !strings.Contains(emitted[0], "[REDACTED]") {
		t.Fatalf("expected redaction marker, got %q", emitted[0])
	}

	// Second call within minInterval is buffered and throttled.
	s.OnOutput("stderr", []byte("buffered-line\n"))
	if len(emitted) != 1 {
		t.Fatalf("expected throttled second chunk, got %d emits", len(emitted))
	}
	if activities != 2 {
		t.Fatalf("expected 2 onActivity calls, got %d", activities)
	}

	// Oversized multi-byte UTF-8 input keeps <= 4096 bytes and valid UTF-8 boundary.
	big := append(bytes.Repeat([]byte("é"), 2500), []byte("END")...)
	s.mu.Lock()
	s.lastEmit = time.Now().Add(-time.Second)
	s.mu.Unlock()
	s.OnOutput("stdout", big)
	if len(emitted) != 2 {
		t.Fatalf("expected emit after interval elapsed, got %d", len(emitted))
	}
	tail := emitted[1]
	if len(tail) > maxCodeLiveOutputBytes {
		t.Fatalf("tail length %d exceeds cap %d", len(tail), maxCodeLiveOutputBytes)
	}
	if !utf8.ValidString(tail) {
		t.Fatalf("expected valid UTF-8 tail after truncation")
	}
	if !strings.HasSuffix(tail, "END") {
		t.Fatalf("expected tail to keep newest suffix END, got %q", tail[len(tail)-10:])
	}
}
