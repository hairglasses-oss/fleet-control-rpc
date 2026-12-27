package probe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

var cwNow = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

const cwID1 = "019e0000-0000-7000-8000-000000000001"

func cwMetaLine(id, cwd, originator, parent string) string {
	p := ""
	if parent != "" {
		p = `,"parent_thread_id":"` + parent + `"`
	}
	return fmt.Sprintf(`{"timestamp":"2026-11-13T09:00:00.000Z","type":"session_meta","payload":{"id":%q,"cwd":%q,"originator":%q%s,"base_instructions":"SECRET-BODY"}}`, id, cwd, originator, p)
}

func cwEv(ts, typ string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":%q}}`, ts, typ)
}

// cwTokenWall is a token_count row whose primary is at pct with resets_at epoch;
// under info when nested.
func cwTokenWall(ts string, pct float64, resets int64, nested bool) string {
	rl := fmt.Sprintf(`{"primary":{"used_percent":%v,"resets_at":%d,"window_minutes":300},"credits":{"has_credits":false,"unlimited":false,"balance":"0"}}`, pct, resets)
	if nested {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"rate_limits":%s}}}`, ts, rl)
	}
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","rate_limits":%s}}`, ts, rl)
}

func cwTokenNoPrimary(ts string, credits string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":null,"credits":%s}}}`, ts, credits)
}

func cwTokenOK(ts string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":12.5,"resets_at":1795136560}}}}`, ts)
}

func cwWrite(t *testing.T, home, name string, mtime time.Time, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", "2026", "11", "13")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return p
}

func cwScanHomes(t *testing.T, o CodexWallOptions, homes ...string) map[string]string {
	t.Helper()
	o.Homes = homes
	o.Cache = &CodexWallCache{}
	o.Wait = true
	o.Build = "testbuild"
	facts := map[string]string{}
	runCodexWall(context.Background(), o, func(string) string { return "/home/user" }, func() time.Time { return cwNow }, cwNow, facts)
	return facts
}

func cwRows(f map[string]string) []string {
	var out []string
	for k, v := range f {
		if strings.HasPrefix(k, factCWRowPrefix) {
			out = append(out, k+" "+v)
		}
	}
	sort.Strings(out)
	return out
}

func TestCodexWallStates(t *testing.T) {
	future := cwNow.Add(26 * time.Hour).Unix()
	past := cwNow.Add(-time.Hour).Unix()
	home := filepath.Join(t.TempDir(), "codex-acct-01")
	recent := cwNow.Add(-time.Hour)
	// 1: wall then task_complete, reset in the future => stopped_at_wall
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000001.jsonl", recent,
		cwMetaLine(cwID1, "/home/user/proj/a", "codex_cli", "019e0000-0000-7000-8000-0000000000aa"),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenOK("2026-11-13T10:01:00.000Z"),
		cwTokenWall("2026-11-13T10:02:00.000Z", 100, future, false),
		cwTokenNoPrimary("2026-11-13T10:02:01.000Z", `{"has_credits":false,"unlimited":false,"balance":"0"}`),
		cwEv("2026-11-13T10:02:02.000Z", "task_complete"))
	// 2: wall, aborted, reset past => wall_passed (nested under info)
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000002.jsonl", recent,
		cwMetaLine("019e0000-0000-7000-8000-000000000002", "/home/user", "codex_cli", ""),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenWall("2026-11-13T10:30:00.000Z", 100, past, true),
		cwEv("2026-11-13T10:30:05.000Z", "turn_aborted"))
	// 3: wall, turn still open => walled_open
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000003.jsonl", recent,
		cwMetaLine("019e0000-0000-7000-8000-000000000003", "/srv/x", "codex_cli", ""),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenWall("2026-11-13T11:00:00.000Z", 100, future, false))
	// 4: wall then a new task_started => resumed, not reported
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000004.jsonl", recent,
		cwMetaLine("019e0000-0000-7000-8000-000000000004", "/srv/y", "codex_cli", ""),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenWall("2026-11-13T10:02:00.000Z", 100, future, false),
		cwEv("2026-11-13T10:02:02.000Z", "task_complete"),
		cwEv("2026-11-13T11:00:00.000Z", "task_started"),
		cwTokenOK("2026-11-13T11:01:00.000Z"),
		cwEv("2026-11-13T11:02:00.000Z", "task_complete"))
	// 5: never walled (99.9 %) => scanned, not reported
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000005.jsonl", recent,
		cwMetaLine("019e0000-0000-7000-8000-000000000005", "/srv/z", "codex_cli", ""),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenWall("2026-11-13T10:02:00.000Z", 99.9, future, false),
		cwEv("2026-11-13T10:02:02.000Z", "task_complete"))
	// 6: unlimited credits with no primary => not a wall
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000006.jsonl", recent,
		cwMetaLine("019e0000-0000-7000-8000-000000000006", "/srv/w", "codex_cli", ""),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenNoPrimary("2026-11-13T10:02:00.000Z", `{"has_credits":false,"unlimited":true,"balance":"0"}`),
		cwEv("2026-11-13T10:02:02.000Z", "task_complete"))
	// 7: converter rollout without task_started => skipped_imported
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000007.jsonl", recent,
		cwMetaLine("019e0000-0000-7000-8000-000000000007", "/srv/c", "fleet_session_converter", ""),
		cwTokenWall("2026-11-13T10:02:00.000Z", 100, future, false),
		cwEv("2026-11-13T10:02:02.000Z", "task_complete"))
	// 8: outside the mtime window => never read
	cwWrite(t, home, "rollout-2026-11-10T01-00-00-019e0000-0000-7000-8000-000000000008.jsonl", cwNow.Add(-72*time.Hour),
		cwMetaLine("019e0000-0000-7000-8000-000000000008", "/srv/old", "codex_cli", ""),
		cwEv("2026-11-10T10:00:00.000Z", "task_started"),
		cwTokenWall("2026-11-10T10:02:00.000Z", 100, future, false),
		cwEv("2026-11-10T10:02:02.000Z", "task_complete"))

	f := cwScanHomes(t, CodexWallOptions{}, home)
	if f[factCWState] != "observed" || f[factCWScanned] != "7" || f[factCWUnreadable] != "0" || f[factCWImported] != "1" {
		t.Fatalf("header facts wrong: %v", f)
	}
	if f[factCWCounts] != "stopped_at_wall=1 walled_open=1 wall_passed=1" {
		t.Fatalf("counts: %q", f[factCWCounts])
	}
	if f[factCWWindow] != "48" || f[factCWHomes] != "1" || f[factCWBuild] != "testbuild" {
		t.Fatalf("window/homes/build: %v", f)
	}
	rows := cwRows(f)
	if len(rows) != 3 {
		t.Fatalf("rows: %v", rows)
	}
	want := []string{
		"codexwall.t.0 thread=" + cwID1 + " home=codex-acct-01 cwd=~/proj/a parent=019e0000-0000-7000-8000-0000000000aa state=stopped_at_wall wall_at=2026-11-13T10:02:00Z resets_at=" + time.Unix(future, 0).UTC().Format(time.RFC3339) + " last_row_at=2026-11-13T10:02:02Z life=complete pct=100.0",
		"codexwall.t.1 thread=019e0000-0000-7000-8000-000000000003 home=codex-acct-01 cwd=/srv/x parent=- state=walled_open wall_at=2026-11-13T11:00:00Z resets_at=" + time.Unix(future, 0).UTC().Format(time.RFC3339) + " last_row_at=2026-11-13T11:00:00Z life=started pct=100.0",
		"codexwall.t.2 thread=019e0000-0000-7000-8000-000000000002 home=codex-acct-01 cwd=~ parent=- state=wall_passed wall_at=2026-11-13T10:30:00Z resets_at=" + time.Unix(past, 0).UTC().Format(time.RFC3339) + " last_row_at=2026-11-13T10:30:05Z life=aborted pct=100.0",
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row %d\n got %s\nwant %s", i, rows[i], want[i])
		}
	}
	for _, r := range rows {
		if strings.Contains(r, "SECRET-BODY") {
			t.Fatal("a message body leaked into a row")
		}
	}
}

func TestCodexWallNoWalledThreadIsObservedZeroNotAbsent(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".codex")
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+cwID1+".jsonl", cwNow.Add(-time.Hour),
		cwMetaLine(cwID1, "/srv/a", "codex_cli", ""),
		cwEv("2026-11-13T10:00:00.000Z", "task_started"),
		cwTokenOK("2026-11-13T10:02:00.000Z"),
		cwEv("2026-11-13T10:02:02.000Z", "task_complete"))
	f := cwScanHomes(t, CodexWallOptions{}, home)
	if f[factCWState] != "observed" || f[factCWCounts] != "stopped_at_wall=0 walled_open=0 wall_passed=0" || len(cwRows(f)) != 0 || f[factCWScanned] != "1" {
		t.Fatalf("zero walled must read observed with zero counts: %v", f)
	}
	// A host with no Codex home at all still reads observed, and says homes=0.
	f = cwScanHomes(t, CodexWallOptions{}, filepath.Join(t.TempDir(), "nope"))
	if f[factCWState] != "observed" || f[factCWHomes] != "0" || f[factCWScanned] != "0" {
		t.Fatalf("no home: %v", f)
	}
}

func TestCodexWallUnreadableIsCountedNeverNotWalled(t *testing.T) {
	home := t.TempDir()
	mt := cwNow.Add(-time.Hour)
	// first line over the 4 MiB cap
	big := `{"timestamp":"2026-11-13T09:00:00.000Z","type":"session_meta","payload":{"id":"x","base_instructions":"` + strings.Repeat("a", codexWallMetaCap+10) + `"}}`
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000011.jsonl", mt, big,
		cwEv("2026-11-13T10:00:00.000Z", "task_started"), cwTokenWall("2026-11-13T10:02:00.000Z", 100, cwNow.Add(time.Hour).Unix(), false))
	// meta is not session_meta
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000012.jsonl", mt, cwEv("2026-11-13T10:00:00.000Z", "task_started"))
	// tail with only garbage event rows
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-019e0000-0000-7000-8000-000000000013.jsonl", mt,
		cwMetaLine("019e0000-0000-7000-8000-000000000013", "/x", "codex_cli", ""), `{"event_msg" broken`, `{"rate_limits" broken`)
	f := cwScanHomes(t, CodexWallOptions{}, home)
	if f[factCWUnreadable] != "3" || f[factCWScanned] != "3" {
		t.Fatalf("unreadable: %v", f)
	}
	if f[factCWUnreadWhy] != "bad_meta=1 meta_too_large=1 tail_unparsable=1" {
		t.Fatalf("reasons: %q", f[factCWUnreadWhy])
	}
	if len(cwRows(f)) != 0 || strings.Contains(f[factCWCounts], "=1") {
		t.Fatalf("unreadable rollouts must not appear as threads: %v", f)
	}
}

func TestCodexWallTailWindowAndPartialLine(t *testing.T) {
	home := t.TempDir()
	future := cwNow.Add(time.Hour).Unix()
	pad := `{"timestamp":"2026-11-13T09:30:00.000Z","type":"response_item","payload":{"type":"message","text":"` + strings.Repeat("p", 200<<10) + `"}}`
	lines := []string{cwMetaLine(cwID1, "/x", "codex_cli", ""), cwEv("2026-11-13T10:00:00.000Z", "task_started")}
	for i := 0; i < 5; i++ { // 1 MiB of padding pushes the first lines out of the 512 KiB tail
		lines = append(lines, pad)
	}
	lines = append(lines, cwTokenWall("2026-11-13T10:02:00.000Z", 100, future, false), cwEv("2026-11-13T10:02:02.000Z", "task_complete"))
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+cwID1+".jsonl", cwNow.Add(-time.Hour), lines...)
	f := cwScanHomes(t, CodexWallOptions{}, home)
	rows := cwRows(f)
	if len(rows) != 1 || !strings.Contains(rows[0], "state=stopped_at_wall") || !strings.Contains(rows[0], "life=complete") {
		t.Fatalf("a wall in the tail must be found past a partial first line: %v %v", rows, f)
	}
}

func TestCodexWallRowCapFileCapAndOrder(t *testing.T) {
	home := t.TempDir()
	future := cwNow.Add(time.Hour).Unix()
	for i := 0; i < 45; i++ {
		id := fmt.Sprintf("019e0000-0000-7000-8000-%012d", i)
		cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+id+".jsonl", cwNow.Add(-time.Duration(i+1)*time.Minute),
			cwMetaLine(id, "/x", "codex_cli", ""),
			cwEv("2026-11-13T10:00:00.000Z", "task_started"),
			cwTokenWall(fmt.Sprintf("2026-11-13T10:%02d:00.000Z", i), 100, future, false),
			cwEv("2026-11-13T11:00:00.000Z", "task_complete"))
	}
	f := cwScanHomes(t, CodexWallOptions{MaxFiles: 44}, home)
	if f[factCWScanned] != "44" || f[factCWCapped] != "1" {
		t.Fatalf("file cap: %v", f)
	}
	if f[factCWTruncated] != "4" || len(cwRows(f)) != MaxCodexWallRows {
		t.Fatalf("row cap: truncated=%q rows=%d", f[factCWTruncated], len(cwRows(f)))
	}
	if f[factCWCounts] != "stopped_at_wall=44 walled_open=0 wall_passed=0" {
		t.Fatalf("counts are before the row cap: %q", f[factCWCounts])
	}
	// newest wall first
	if !strings.Contains(f[factCWRowPrefix+"0"], "wall_at=2026-11-13T10:43:00Z") {
		t.Fatalf("row 0 is not the newest wall: %s", f[factCWRowPrefix+"0"])
	}
}

func TestCodexWallDeadlineReportsPartialAsErrorTimeout(t *testing.T) {
	home := t.TempDir()
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+cwID1+".jsonl", cwNow.Add(-time.Hour),
		cwMetaLine(cwID1, "/x", "codex_cli", ""), cwEv("2026-11-13T10:00:00.000Z", "task_started"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := scanCodexWall(ctx, CodexWallOptions{Build: "b", Homes: []string{home}}, []string{home}, "/home/user", cwNow)
	if f[factCWState] != "error" || f[factCWReason] != "timeout" || f[factCWScanned] != "0" {
		t.Fatalf("deadline: %v", f)
	}
}

func TestCodexWallReadOnlyAndSkipsNonRollouts(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("TOKEN"), 0o000); err != nil {
		t.Fatal(err)
	}
	p := cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+cwID1+".jsonl", cwNow.Add(-time.Hour),
		cwMetaLine(cwID1, "/x", "codex_cli", ""), cwEv("2026-11-13T10:00:00.000Z", "task_started"))
	cwWrite(t, home, "notes.jsonl", cwNow.Add(-time.Hour), "{}")
	before := cwTree(t, home)
	f := cwScanHomes(t, CodexWallOptions{}, home)
	if f[factCWScanned] != "1" || f[factCWUnreadable] != "0" {
		t.Fatalf("only rollout files under sessions/ are read: %v", f)
	}
	if after := cwTree(t, home); after != before {
		t.Fatalf("the scan changed the Codex home:\n%s\n%s", before, after)
	}
	if fi, _ := os.Stat(p); !fi.ModTime().Equal(cwNow.Add(-time.Hour)) {
		t.Fatal("mtime changed")
	}
}

func cwTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil {
			fi, _ := d.Info()
			fmt.Fprintf(&b, "%s %d %d %v\n", p, fi.Size(), fi.ModTime().UnixNano(), fi.Mode())
		}
		return nil
	})
	return b.String()
}

func TestCodexWallDefaultHomesAndEnvOverride(t *testing.T) {
	h := t.TempDir()
	for _, d := range []string{".codex", ".codex-acct/codex-acct-01", ".codex-acct/codex-acct-02"} {
		if err := os.MkdirAll(filepath.Join(h, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(h, ".codex-acct", "stray.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	get := func(k string) string {
		if k == "HOME" {
			return h
		}
		return ""
	}
	got := codexWallHomes(CodexWallOptions{}, get)
	want := []string{filepath.Join(h, ".codex"), filepath.Join(h, ".codex-acct/codex-acct-01"), filepath.Join(h, ".codex-acct/codex-acct-02")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("default homes %v want %v", got, want)
	}
	env := func(k string) string {
		switch k {
		case "HOME":
			return h
		case EnvCodexWallHomes:
			return "~/a: /b/c "
		}
		return ""
	}
	if got := codexWallHomes(CodexWallOptions{}, env); strings.Join(got, ",") != filepath.Join(h, "a")+",/b/c" {
		t.Fatalf("env homes %v", got)
	}
}

func TestCodexWallCacheAndCadenceNeverBlockTick(t *testing.T) {
	home := t.TempDir()
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+cwID1+".jsonl", cwNow.Add(-time.Hour),
		cwMetaLine(cwID1, "/x", "codex_cli", ""), cwEv("2026-11-13T10:00:00.000Z", "task_started"))
	cache := &CodexWallCache{}
	o := CodexWallOptions{Homes: []string{home}, Cache: cache, Build: "b"}
	env := func(string) string { return "/home/user" }
	clock := func() time.Time { return cwNow }
	facts := map[string]string{}
	runCodexWall(context.Background(), o, env, clock, cwNow, facts) // daemon: no Wait
	cache.wg.Wait()
	facts = map[string]string{}
	runCodexWall(context.Background(), o, env, clock, cwNow.Add(time.Minute), facts)
	if facts[factCWState] != "observed" {
		t.Fatalf("second tick must publish the cached scan: %v", facts)
	}
	// within Every no new scan is claimed; after Every one is
	if cache.claim(cwNow.Add(4*time.Minute), DefaultCodexWallEvery) {
		t.Fatal("scan claimed inside the cadence")
	}
	if !cache.claim(cwNow.Add(6*time.Minute), DefaultCodexWallEvery) {
		t.Fatal("no scan after the cadence")
	}
	if cache.claim(cwNow.Add(12*time.Minute), DefaultCodexWallEvery) {
		t.Fatal("a second scan was claimed while one is in flight")
	}
}

func TestCodexWallCollectOnlyLiveHost(t *testing.T) {
	// Wait makes a scan finish inside the call, so a collector that wrongly ran
	// would publish codexwall.state before the assertion.
	opts := func() Options {
		return Options{Now: func() time.Time { return cwNow }, CodexWall: CodexWallOptions{Wait: true, Cache: &CodexWallCache{}, Homes: []string{t.TempDir()}}}
	}
	facts := map[string]string{}
	collectCodexWall(context.Background(), RealSource{Root: "/captured"}, opts(), cwNow, facts)
	collectCodexWall(context.Background(), fakeSourceForCW{}, opts(), cwNow, facts)
	if len(facts) != 0 {
		t.Fatalf("a captured or non-real source must publish nothing: %v", facts)
	}
	collectCodexWall(context.Background(), RealSource{NoExec: true}, opts(), cwNow, facts)
	if facts[factCWState] != "observed" {
		t.Fatalf("the live host (even with --no-exec, nothing is executed) must publish: %v", facts)
	}
}

func TestCodexWallRowIsSplittableAndSafe(t *testing.T) {
	r := cwThread{Thread: "id with space", Home: "h", Cwd: "/a b/c=d\n" + strings.Repeat("z", 200), State: CWStopped, Life: "complete"}.entry()
	for _, w := range strings.Fields(r) {
		if strings.Count(w, "=") != 1 {
			t.Fatalf("word %q is not key=value: %s", w, r)
		}
	}
	if strings.Contains(r, "\n") || len(r) > 600 {
		t.Fatalf("unsafe or oversized row (%d bytes): %s", len(r), r)
	}
}

// fakeSourceForCW satisfies Source without being a RealSource.
type fakeSourceForCW struct{ RealSource }

// The per-scan read cap must not hide old walled threads: files over the cap
// are counted (files_capped, the list is incomplete) and read on a later scan,
// once the newer files are cache hits; an unchanged file is never re-read.
func TestCodexWallFileCacheDrainsTheCap(t *testing.T) {
	home := t.TempDir()
	future := cwNow.Add(time.Hour).Unix()
	var paths []string
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("019e0000-0000-7000-8000-%012d", 100+i)
		paths = append(paths, cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+id+".jsonl", cwNow.Add(-time.Duration(i+1)*time.Minute),
			cwMetaLine(id, "/x", "codex_cli", ""),
			cwEv("2026-11-13T10:00:00.000Z", "task_started"),
			cwTokenWall(fmt.Sprintf("2026-11-13T10:%02d:00.000Z", i), 100, future, false),
			cwEv("2026-11-13T11:00:00.000Z", "task_complete")))
	}
	o := CodexWallOptions{Build: "b", Homes: []string{home}, MaxFiles: 1}
	var files map[string]cwFileEntry
	want := []struct{ scanned, capped string }{{"1", "2"}, {"2", "1"}, {"3", ""}}
	for i, w := range want {
		var f map[string]string
		f, files = scanCodexWallCached(context.Background(), o, []string{home}, "/home/user", cwNow, files)
		if f[factCWScanned] != w.scanned || f[factCWCapped] != w.capped {
			t.Fatalf("scan %d: scanned=%q capped=%q, want %q %q (%v)", i+1, f[factCWScanned], f[factCWCapped], w.scanned, w.capped, f)
		}
		if len(cwRows(f)) != i+1 {
			t.Fatalf("scan %d: %d rows, want %d", i+1, len(cwRows(f)), i+1)
		}
	}
	// A cache hit is classified at the new now: past the reset it reads wall_passed.
	later := cwNow.Add(2 * time.Hour)
	f, _ := scanCodexWallCached(context.Background(), o, []string{home}, "/home/user", later, files)
	if f[factCWCounts] != "stopped_at_wall=0 walled_open=0 wall_passed=3" || f[factCWCapped] != "" {
		t.Fatalf("cached entries must be re-classified, not re-read: %v", f)
	}
	// A changed file is a miss and is re-read (resumed thread: no longer walled).
	if err := os.WriteFile(paths[0], []byte(cwMetaLine("019e0000-0000-7000-8000-000000000100", "/x", "codex_cli", "")+"\n"+
		cwEv("2026-11-13T12:00:00.000Z", "task_started")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(paths[0], cwNow, cwNow); err != nil {
		t.Fatal(err)
	}
	f, files = scanCodexWallCached(context.Background(), o, []string{home}, "/home/user", cwNow, files)
	if f[factCWCounts] != "stopped_at_wall=2 walled_open=0 wall_passed=0" || len(files) != 3 {
		t.Fatalf("a changed file must be re-read: %v (cache %d)", f, len(files))
	}
	// A file that left the window leaves the cache.
	if err := os.Chtimes(paths[2], cwNow.Add(-72*time.Hour), cwNow.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, files = scanCodexWallCached(context.Background(), o, []string{home}, "/home/user", cwNow, files)
	if len(files) != 2 {
		t.Fatalf("cache must hold only files seen this scan, got %d", len(files))
	}
}

func TestCodexWallSecondaryLimitWalls(t *testing.T) {
	home := t.TempDir()
	sec := fmt.Sprintf(`{"timestamp":"2026-11-13T10:30:00.000Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":40.0,"resets_at":%d},"secondary":{"used_percent":100.0,"resets_at":%d}}}}`,
		cwNow.Add(time.Hour).Unix(), cwNow.Add(48*time.Hour).Unix())
	cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+cwID1+".jsonl", cwNow.Add(-time.Hour),
		cwMetaLine(cwID1, "/x", "codex_cli", ""), cwEv("2026-11-13T10:00:00.000Z", "task_started"), sec,
		cwEv("2026-11-13T10:31:00.000Z", "task_complete"))
	rows := cwRows(cwScanHomes(t, CodexWallOptions{}, home))
	want := "resets_at=" + cwNow.Add(48*time.Hour).UTC().Format(time.RFC3339)
	if len(rows) != 1 || !strings.Contains(rows[0], "state=stopped_at_wall") || !strings.Contains(rows[0], "pct=100.0") || !strings.Contains(rows[0], want) {
		t.Fatalf("a secondary-only wall must read stopped_at_wall with the secondary reset: %v", rows)
	}
}

// countCtx is a context whose Err turns DeadlineExceeded from call number
// failAt on (0: never); calls counts every Err call.
type countCtx struct {
	context.Context
	calls, failAt int
}

func (c *countCtx) Err() error {
	c.calls++
	if c.failAt > 0 && c.calls >= c.failAt {
		return context.DeadlineExceeded
	}
	return nil
}

// A deadline hit while reading leaves the files never reached counted as
// capped (the list is incomplete), not silently dropped.
func TestCodexWallDeadlineMidReadCountsUnreachedAsCapped(t *testing.T) {
	home := t.TempDir()
	future := cwNow.Add(time.Hour).Unix()
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("019e0000-0000-7000-8000-%012d", 200+i)
		cwWrite(t, home, "rollout-2026-11-13T01-00-00-"+id+".jsonl", cwNow.Add(-time.Duration(i+1)*time.Minute),
			cwMetaLine(id, "/x", "codex_cli", ""), cwEv("2026-11-13T10:00:00.000Z", "task_started"),
			cwTokenWall("2026-11-13T10:30:00.000Z", 100, future, false), cwEv("2026-11-13T11:00:00.000Z", "task_complete"))
	}
	o := CodexWallOptions{Build: "b", Homes: []string{home}}
	probe := &countCtx{Context: context.Background()}
	if f, _ := scanCodexWallCached(probe, o, []string{home}, "/home/user", cwNow, nil); f[factCWScanned] != "2" {
		t.Fatalf("baseline scan: %v", f)
	}
	ctx := &countCtx{Context: context.Background(), failAt: probe.calls} // the last read's check fails
	f, files := scanCodexWallCached(ctx, o, []string{home}, "/home/user", cwNow, nil)
	if f[factCWState] != "error" || f[factCWReason] != "timeout" || f[factCWScanned] != "1" || f[factCWCapped] != "1" || len(files) != 1 {
		t.Fatalf("deadline mid-read: %v (cache %d)", f, len(files))
	}
}
