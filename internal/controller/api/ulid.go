package api

import (
	"crypto/rand"
	"io"
	"time"
)

// crockford is the Crockford base32 alphabet in lower case. The agent's
// placement id rule (^[a-z0-9][a-z0-9-]{3,63}$, agent.Validate) refuses
// upper case, and lower case keeps the same byte order (digits sort before
// letters, letters in alphabet order), so ids stay lexically time-ordered.
const crockford = "0123456789abcdefghjkmnpqrstvwxyz"

// NewPlacementID returns a 26-character ULID: a 48-bit millisecond timestamp
// followed by 80 random bits, Crockford base32, lower case. Two ids drawn in
// different milliseconds sort by time. rnd nil means crypto/rand.
func NewPlacementID(now time.Time, rnd io.Reader) string {
	var b [16]byte
	ms := now.UnixMilli()
	if ms < 0 {
		ms = 0
	}
	for i := 0; i < 6; i++ {
		b[i] = byte(uint64(ms) >> (8 * (5 - i)))
	}
	if rnd == nil {
		rnd = rand.Reader
	}
	if _, err := io.ReadFull(rnd, b[6:]); err != nil {
		// A broken injected reader must not yield a predictable id.
		if _, err2 := io.ReadFull(rand.Reader, b[6:]); err2 != nil {
			panic("api: no entropy: " + err2.Error())
		}
	}
	// 128 bits are read as 130 bits with two leading zero bits: 26 groups of 5.
	var out [26]byte
	for i := 0; i < 26; i++ {
		v := 0
		for k := 0; k < 5; k++ {
			pos := i*5 + k - 2
			bit := 0
			if pos >= 0 {
				bit = int(b[pos/8]>>(7-uint(pos%8))) & 1
			}
			v = v<<1 | bit
		}
		out[i] = crockford[v]
	}
	return string(out[:])
}
