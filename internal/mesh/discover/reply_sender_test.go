package discover

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReplySenderProcessProof(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const sibling = "00000000-0000-4000-8000-000000000002"
	now := time.Now()
	for _, tc := range []struct {
		name                      string
		args                      []string
		parent                    int
		start                     string
		consent, sibling, expired bool
		want                      string
		err                       error
	}{
		{"standalone", []string{"codex", "-m", "fixture", "resume", id}, 501, "123", true, false, false, id, nil},
		{"conflicting ambient id", []string{"codex"}, 501, "123", true, false, false, "", errReplySenderUnavailable},
		{"different thread", []string{"codex", "resume", sibling}, 501, "123", true, false, false, "", errReplySenderUnavailable},
		{"unrelated", []string{"codex"}, 1, "123", true, false, false, "", errReplySenderUnavailable},
		{"pid reused", []string{"codex"}, 501, "789", true, false, false, "", errReplySenderUnavailable},
		{"expired lease", []string{"codex"}, 501, "123", true, false, true, "", errReplySenderUnavailable},
		{"no consent", []string{"codex"}, 501, "123", false, false, false, "", errReplySenderUnavailable},
		{"agents shared", []string{"codex", "--model", "fixture", "agents"}, 501, "123", true, false, false, "", errSharedThreadIdentity},
		{"app server", []string{"codex", "app-server"}, 501, "123", true, false, false, "", errSharedThreadIdentity},
		{"multiple owners", []string{"codex"}, 501, "123", true, true, false, "", errSharedThreadIdentity},
		{"unknown mode", []string{"codex", "remote-control"}, 501, "123", true, false, false, "", errReplySenderUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakeProc(t)
			fp.add(501, 1, "codex", tc.start, "", tc.args...)
			fp.add(502, tc.parent, "fleet-mesh", "234", "", "fleet-mesh")
			row := ProviderBinding{Provider: ToolCodex, ThreadID: id, PID: 501, ProcStart: "123", MailboxConsent: tc.consent}
			b := ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: "node-1", Source: "native-session-owner", ObservedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute), Bindings: []ProviderBinding{row}}
			if tc.sibling {
				row.ThreadID = sibling
				b.Bindings = append(b.Bindings, row)
			}
			if tc.expired {
				b.ExpiresAt = now
			}
			raw, err := json.Marshal(b)
			must(t, err)
			path := filepath.Join(t.TempDir(), "bindings.json")
			must(t, os.WriteFile(path, raw, 0600))
			t.Setenv("CODEX_THREAD_ID", id)
			if tc.name == "conflicting ambient id" {
				t.Setenv("CODEX_THREAD_ID", sibling)
			}
			got, err := replySenderFrom(path, "node-1", Proc{Root: fp.root}, 502, now)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("got %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
