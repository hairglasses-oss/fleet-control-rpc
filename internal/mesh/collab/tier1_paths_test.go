package collab

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckTier1Paths(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$#" = 7 ] && [ "$1" = conflict-check ] && [ "$2" = --repo ] && [ "$3" = project ] && [ "$4" = --json ] && [ "$5" = --paths ] && [ "$6" = "a one" ] && [ "$7" = b ] || exit 97
echo "conflict-check: OK" >&2
printf '%s\n' "$RESULT"
exit "$STATUS"
`
	if err := os.WriteFile(filepath.Join(dir, "hg-tier1"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		result, status string
		clear          bool
	}{
		{`{"paths":["b","a one"],"conflicts":[]}`, "0", true},
		{`{"paths":["a one","b"],"conflicts":[{"holder":"peer"}]}`, "0", false},
		{`{"paths":["a one"],"conflicts":[]}`, "0", false},
		{`{"paths":["a one","c"],"conflicts":[]}`, "0", false},
		{`{"paths":["a one","b"],"conflicts":null}`, "0", false},
		{`{"paths":["a one","b"]}`, "0", false},
		{`{"paths":["a one","b"],"conflicts":[]}`, "1", false},
		{"conflict-check: OK", "0", false},
		{"", "0", false},
	} {
		t.Setenv("RESULT", tc.result)
		t.Setenv("STATUS", tc.status)
		clear, detail, err := CheckTier1Paths(context.Background(), "project", []string{"a one", "b"})
		if clear != tc.clear || (clear && err != nil) {
			t.Fatalf("result=%s status=%s clear=%v detail=%s err=%v", tc.result, tc.status, clear, detail, err)
		}
	}
}
