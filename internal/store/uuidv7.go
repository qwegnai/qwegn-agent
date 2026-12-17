package store

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"time"
)

type uuidv7State struct {
	mu      sync.Mutex
	lastMS  uint64
	lastSeq uint16
}

//nolint:gochecknoglobals // mutex-guarded RFC 9562 monotonic UUIDv7 generator state required by package-level NewID().
var globalUUIDv7 uuidv7State

// NewID returns a lowercase RFC 9562 monotonic UUIDv7 string backed by crypto/rand.
func NewID() string {
	return globalUUIDv7.next(time.Now().UTC())
}

func (g *uuidv7State) next(now time.Time) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// crypto/rand.Read on Darwin never fails in normal operation; fallback uses time bits.
		binary.BigEndian.PutUint64(raw[8:], uint64(now.UnixNano()))
	}

	ms := uint64(max(now.UnixMilli(), 0))
	randA := binary.BigEndian.Uint16(raw[6:8]) & 0x0FFF

	g.mu.Lock()
	switch {
	case ms > g.lastMS:
		g.lastMS = ms
		g.lastSeq = randA
	case g.lastSeq < 0x0FFF:
		ms = g.lastMS
		g.lastSeq++
		randA = g.lastSeq
	default:
		g.lastMS++
		ms = g.lastMS
		g.lastSeq = 0
		randA = 0
	}
	g.mu.Unlock()

	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], ms)
	copy(raw[0:6], tsBuf[2:8])

	// Set version 7 in high nibble of byte 6 and monotonic 12-bit rand_a.
	raw[6] = 0x70 | byte((randA>>8)&0x0F)
	raw[7] = byte(randA & 0xFF)

	// Set RFC 9562 variant 10xx in byte 8.
	raw[8] = (raw[8] & 0x3F) | 0x80

	return fmt.Sprintf(
		"%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(raw[0:4]),
		binary.BigEndian.Uint16(raw[4:6]),
		binary.BigEndian.Uint16(raw[6:8]),
		binary.BigEndian.Uint16(raw[8:10]),
		raw[10:16],
	)
}
