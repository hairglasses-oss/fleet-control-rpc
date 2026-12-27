package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestReplaceSessionsAndStale(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	// No meta row: empty and stale.
	rows, stale, err := s.Sessions(ctx, "node-1", t0)
	if err != nil || len(rows) != 0 || !stale || rows == nil {
		t.Fatalf("empty Sessions = %#v stale=%v err=%v", rows, stale, err)
	}

	obsAt := t0.Add(-5 * time.Second)
	body := model.SessionsBody{
		Schema: model.SchemaSessions, Host: "node-1", ObservedAt: obsAt,
		Sessions: []model.Session{
			{
				SessionID: "s-b", Name: "api", NameSource: "cli", Tool: "claude", Kind: "interactive", Status: "busy", Cwd: "/work/a",
				Pid: 4242, ProcStart: "Sat Nov  7 11:00:00 2026", Tmux: "agent-1", JobID: "j1", Inbox: "uds", SeenAt: t0.Add(-time.Second),
			},
			{SessionID: "s-a", Tool: "codex", Inbox: "socket:/tmp/not-a-path", SeenAt: t0},
			{SessionID: "s-c", Tool: "codex", Inbox: "tmux", SeenAt: t0},
			{SessionID: "s-d", Tool: "codex", Inbox: "", SeenAt: t0},
		},
	}
	if err := s.ReplaceSessions(ctx, "node-1", body, t0); err != nil {
		t.Fatal(err)
	}
	// Another host is unaffected by replacing node-1.
	other := model.SessionsBody{
		Schema: model.SchemaSessions, Host: "node-2", ObservedAt: t0,
		Sessions: []model.Session{{SessionID: "x", Tool: "claude", Inbox: "none", SeenAt: t0}},
	}
	if err := s.ReplaceSessions(ctx, "node-2", other, t0); err != nil {
		t.Fatal(err)
	}

	rows, stale, err = s.Sessions(ctx, "node-1", t0)
	if err != nil || stale {
		t.Fatalf("Sessions err=%v stale=%v", err, stale)
	}
	if len(rows) != 4 || rows[0].SessionID != "s-a" || rows[1].SessionID != "s-b" || rows[2].SessionID != "s-c" || rows[3].SessionID != "s-d" {
		t.Fatalf("order = %+v", rows)
	}
	if rows[0].Inbox != "none" || rows[2].Inbox != "tmux" || rows[3].Inbox != "none" || rows[1].Inbox != "uds" {
		t.Fatalf("inbox = %q %q %q %q", rows[0].Inbox, rows[1].Inbox, rows[2].Inbox, rows[3].Inbox)
	}
	b := rows[1]
	if b.Name != "api" || b.NameSource != "cli" || b.Tool != "claude" || b.Kind != "interactive" || b.Status != "busy" || b.Cwd != "/work/a" ||
		b.Pid != 4242 || b.ProcStart != "Sat Nov  7 11:00:00 2026" || b.Tmux != "agent-1" || b.JobID != "j1" || !b.SeenAt.Equal(t0.Add(-time.Second)) {
		t.Fatalf("s-b = %+v", b)
	}

	// Meta row stamps.
	var observed, received string
	if err := s.DB().QueryRow(`SELECT observed_at, received_at FROM fleet_sessions_meta WHERE hid='node-1'`).Scan(&observed, &received); err != nil {
		t.Fatal(err)
	}
	if observed != ts(obsAt) || received != ts(t0) {
		t.Fatalf("meta observed=%s received=%s", observed, received)
	}
	var rowObs string
	if err := s.DB().QueryRow(`SELECT observed_at FROM fleet_sessions WHERE hid='node-1' AND session_id='s-a'`).Scan(&rowObs); err != nil || rowObs != ts(obsAt) {
		t.Fatalf("row observed_at = %q, %v", rowObs, err)
	}

	// Stale boundary: 60 s old is fresh, 61 s is stale; rows are not deleted.
	if _, stale, _ := s.Sessions(ctx, "node-1", t0.Add(60*time.Second)); stale {
		t.Fatal("stale at exactly 60s")
	}
	rows, stale, _ = s.Sessions(ctx, "node-1", t0.Add(61*time.Second))
	if !stale || len(rows) != 4 {
		t.Fatalf("at 61s: stale=%v rows=%d", stale, len(rows))
	}

	// Wholesale replace: the second body removes s-a..s-d and refreshes the stamps.
	t1 := t0.Add(2 * time.Minute)
	body2 := model.SessionsBody{
		Schema: model.SchemaSessions, Host: "node-1", ObservedAt: t1,
		Sessions: []model.Session{{SessionID: "s-z", Tool: "claude", Inbox: "uds", SeenAt: t1}},
	}
	if err := s.ReplaceSessions(ctx, "node-1", body2, t1); err != nil {
		t.Fatal(err)
	}
	rows, stale, _ = s.Sessions(ctx, "node-1", t1.Add(10*time.Second))
	if len(rows) != 1 || rows[0].SessionID != "s-z" || stale {
		t.Fatalf("after replace: rows=%+v stale=%v", rows, stale)
	}
	// An empty body clears the host but keeps it fresh.
	if err := s.ReplaceSessions(ctx, "node-1", model.SessionsBody{ObservedAt: t1}, t1); err != nil {
		t.Fatal(err)
	}
	rows, stale, _ = s.Sessions(ctx, "node-1", t1)
	if len(rows) != 0 || stale {
		t.Fatalf("after empty replace: rows=%+v stale=%v", rows, stale)
	}
	rows, _, _ = s.Sessions(ctx, "node-2", t0)
	if len(rows) != 1 || rows[0].SessionID != "x" {
		t.Fatalf("node-2 disturbed: %+v", rows)
	}
	if err := s.ReplaceSessions(ctx, "", body, t0); err == nil {
		t.Fatal("empty hid accepted")
	}
}
