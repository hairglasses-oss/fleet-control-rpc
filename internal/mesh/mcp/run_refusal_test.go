package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A refused fleet_run carries the controller's own words in reason: the
// decision reason and one line per ineligible candidate, verbatim, so an agent
// sees the receipt counts the controller appends to an S6 waiver refusal
// ("(receipt counts: match=30, mismatch=63, unknown=2)") and not only
// "fcp answered 409". Eligible candidates are not listed. The s6 string has
// the shape of place.receipt.go's fail line.
func TestRunRefusalLiftsControllerReasons(t *testing.T) {
	const s6 = "receipt verdict MISMATCH exit 1; s6 waiver refused: counts.unknown=2 (receipt counts: match=30, mismatch=63, unknown=2)"
	doc := `{"schema":"fleet.placement.v1","state":"FAILED","decision":{"reason":"no eligible host","candidates":[
		{"hid":"node-1","eligible":false,"cause":"receipt","reasons":["` + s6 + `"]},
		{"hid":"node-2","eligible":true},
		{"hid":"node-3","eligible":false,"cause":"labels","reasons":["net unknown","seats unknown"]}]}}`
	var p map[string]any
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		t.Fatal(err)
	}
	why, rej, short := runRefusal(p)
	if why != "no eligible host" {
		t.Fatalf("why = %q, want the decision reason when the top-level reason is empty", why)
	}
	want := []string{"node-1: receipt: " + s6, "node-3: labels: net unknown, seats unknown"}
	if strings.Join(rej, "|") != strings.Join(want, "|") {
		t.Fatalf("rejections = %q, want %q", rej, want)
	}
	// reason's form drops "receipt: " because the first reason starts with "receipt"; labels stays
	wantShort := []string{"node-1: " + s6, "node-3: labels: net unknown, seats unknown"}
	if strings.Join(short, "|") != strings.Join(wantShort, "|") {
		t.Fatalf("short = %q, want %q", short, wantShort)
	}
	// a top-level reason wins over decision.reason
	p["reason"] = "lock:repo:x held by placement p1"
	if why, _, _ := runRefusal(p); why != "lock:repo:x held by placement p1" {
		t.Fatalf("why = %q", why)
	}
	// a document with no decision (non-JSON body, 5xx) lifts nothing and does not panic
	if why, rej, short := runRefusal(map[string]any{"non_json_body": "bad gateway"}); why != "" || rej != nil || short != nil {
		t.Fatalf("got %q %q", why, rej)
	}
}

// The lifted lines are capped; the rest are counted, never dropped silently.
func TestRunRefusalCapsLines(t *testing.T) {
	var cands []any
	for i := 0; i < maxRunRejections+5; i++ {
		cands = append(cands, map[string]any{"hid": fmt.Sprintf("h%02d", i), "eligible": false, "cause": "state"})
	}
	_, rej, _ := runRefusal(map[string]any{"decision": map[string]any{"candidates": cands}})
	if len(rej) != maxRunRejections+1 {
		t.Fatalf("got %d lines, want %d plus one count line", len(rej), maxRunRejections)
	}
	if last := rej[len(rej)-1]; last != "+5 more candidate(s) in placement.decision.candidates" {
		t.Fatalf("count line = %q", last)
	}
}

// The cause word is dropped from reason only when the first reason repeats it
// as a whole word (the live node-1 output read "excluded: excluded:
// workstation-beta ..." and "state: state unverified"); rejections keep "cause: ".
func TestRunRefusalDropsRepeatedCause(t *testing.T) {
	cands := []any{
		map[string]any{"hid": "studio-host-6", "eligible": false, "cause": "excluded", "reasons": []any{"excluded: workstation-beta (excluded host)"}},
		map[string]any{"hid": "node-2", "eligible": false, "cause": "state", "reasons": []any{"state unverified", "unverified"}},
		map[string]any{"hid": "node-4", "eligible": false, "cause": "state", "reasons": []any{"stateless host"}},
		map[string]any{"hid": "node-5", "eligible": false, "cause": "seats"},
	}
	_, rej, short := runRefusal(map[string]any{"decision": map[string]any{"candidates": cands}})
	wantRej := "studio-host-6: excluded: excluded: workstation-beta (excluded host)|node-2: state: state unverified, unverified|node-4: state: stateless host|node-5: seats"
	wantShort := "studio-host-6: excluded: workstation-beta (excluded host)|node-2: state unverified, unverified|node-4: state: stateless host|node-5: seats"
	if got := strings.Join(rej, "|"); got != wantRej {
		t.Fatalf("rejections = %q, want %q", got, wantRej)
	}
	if got := strings.Join(short, "|"); got != wantShort {
		t.Fatalf("short = %q, want %q", got, wantShort)
	}
}
