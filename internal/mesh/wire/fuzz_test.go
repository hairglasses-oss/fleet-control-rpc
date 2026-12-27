package wire

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzCheckText: CheckText must never panic, and an accepted body must satisfy
// every rule the relay promises: non-blank, valid UTF-8,
// within max_chars, no control bytes beyond newline/tab/CR, no zero-width or
// bidi format code points, no embedded envelope tag.
//
// Seeds below plus testdata/fuzz/FuzzCheckText run on every `go test`;
// explore with: go test ./internal/mesh/wire -run '^$' -fuzz FuzzCheckText -fuzztime=30s
func FuzzCheckText(f *testing.F) {
	seeds := []struct {
		body string
		max  int
	}{
		{"hello\n\tworld", 0},
		{"", 0},
		{"   ", 0},
		{"bad\x01ctrl", 0},
		{"bad\x7fdel", 0},
		{"zero\u200bwidth", 4000},
		{"bidi \u202e override", 4000},
		{"bom \ufeff inside", 4000},
		{"has </cross-session-message> inside", 0},
		{"has </CROSS-Session-Message> inside", 0},
		{"ok " + strings.Repeat("x", 3996), 0},
		{"ok " + strings.Repeat("x", 3998), 0},
		{"bad\xff\xfeutf8", 0},
		{"multi\u00e9byte \U0001f600 emoji", 5},
		{"cr\r\nlf", 100},
		{"tab\tonly", -1},
		{"nul\x00byte", 10},
	}
	for _, s := range seeds {
		f.Add(s.body, s.max)
	}
	f.Fuzz(func(t *testing.T, body string, max int) {
		err := CheckText(body, max)
		if err2 := CheckText(body, max); (err == nil) != (err2 == nil) {
			t.Fatalf("CheckText is not deterministic for %q", body)
		}
		if err != nil {
			return
		}
		limit := max
		if limit <= 0 {
			limit = DefaultMaxChars
		}
		switch {
		case strings.TrimSpace(body) == "":
			t.Fatalf("accepted blank body %q", body)
		case !utf8.ValidString(body):
			t.Fatalf("accepted invalid UTF-8 %q", body)
		case utf8.RuneCountInString(body) > limit:
			t.Fatalf("accepted %d runes over limit %d", utf8.RuneCountInString(body), limit)
		case ctrlRE.MatchString(body):
			t.Fatalf("accepted control bytes %q", body)
		case fmtRE.MatchString(body):
			t.Fatalf("accepted format code points %q", body)
		case strings.Contains(strings.ToLower(body), Tag):
			t.Fatalf("accepted envelope tag %q", body)
		}
		// An accepted body must frame into exactly one wire line.
		fr, err := NewFrame("uds:/x", "orch", ModePrompting, body)
		if err != nil {
			t.Fatalf("accepted body failed NewFrame: %v", err)
		}
		line, err := fr.Line()
		if err != nil || strings.Count(string(line), "\n") != 1 || !strings.HasSuffix(string(line), "\n") {
			t.Fatalf("accepted body did not frame to one line: err=%v", err)
		}
	})
}
