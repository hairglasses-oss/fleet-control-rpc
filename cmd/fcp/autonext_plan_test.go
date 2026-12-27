package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type countPlanTransport struct{ calls int }

func (c *countPlanTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return nil, errors.New("no controller transport in the fixture")
}

func TestOfflineCandidateSelection(t *testing.T) {
	fixture, err := os.ReadFile("testdata/candidate-review.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, from, to, decision string
		code                     int
	}{
		{"eligible", "", "", "selected", 0},
		{"future tick", "00:00:00Z", "23:59:00Z", "unknown", 2},
		{"disabled with fresh tick", `"armed"`, `"off"`, "ineligible", 0},
		{"unrecognized state", `"armed"`, `"OK"`, "unknown", 2},
		{"unknown eligibility", `"eligible"`, `"unknown"`, "unknown", 2},
		{"denied", `"eligible"`, `"ineligible"`, "ineligible", 0},
		{"holding", `"armed"`, `"holding"`, "ineligible", 0},
		{"hold set", `"clear"`, `"held"`, "ineligible", 0},
		{"hold unknown", `"clear"`, `"unknown"`, "unknown", 2},
		{"stalled", "2026-01-01T00:00:00Z", "2025-12-31T23:57:59Z", "ineligible", 0},
		{"exact freshness boundary", "2026-01-01T00:00:00Z", "2025-12-31T23:58:00Z", "selected", 0},
		{"expired", "00:10:00Z", "00:01:00Z", "ineligible", 0},
		{"different action", `"review-candidate"`, `"publish"`, "ineligible", 0},
		{"different candidate", `"fixture-sample"`, `"fixture-other"`, "ineligible", 0},
		{"missing intent", `"intent": "review-candidate",`, "", "unknown", 2},
		{"legacy state", string(fixture), `{"state":"armed"}`, "unknown", 2},
		{"duplicate eligibility", `"eligible"`, `"ineligible","eligibility":"eligible"`, "unknown", 2},
		{"wrong type", `"eligible"`, "true", "unknown", 2},
		{"unknown schema", "fixture/v1", "fixture/v2", "unknown", 2},
		{"extra field", `"clear"`, `"clear","health":"OK"`, "unknown", 2},
		{"trailing data", string(fixture), string(fixture) + "{}", "unknown", 2},
		{"oversized", string(fixture), string(fixture) + strings.Repeat(" ", 4096), "unknown", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := string(fixture)
			if tc.from != "" {
				if strings.Count(raw, tc.from) != 1 {
					t.Fatal("control must change exactly one fixture value")
				}
				raw = strings.Replace(raw, tc.from, tc.to, 1)
			}
			var out, diagnostic bytes.Buffer
			transport := &countPlanTransport{}
			env := func(key string) string {
				if key != envURL {
					t.Fatalf("planner accessed environment %q", key)
				}
				return "http://example.invalid"
			}
			code := runAt([]string{"autonext-plan", "review-candidate", "fixture-sample", "2026-01-01T00:01:00Z", raw},
				&out, &diagnostic, env, time.Now, &http.Client{Transport: transport})
			var result map[string]any
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			var action any
			if tc.decision == "selected" {
				action = "review-candidate"
			}
			if code != tc.code || len(result) != 2 || result["decision"] != tc.decision || result["action"] != action || transport.calls != 0 {
				t.Fatalf("code=%d decision=%v action=%v transport_calls=%d", code, result["decision"], result["action"], transport.calls)
			}
		})
	}
}

func TestOfflineCandidateRequestIsExplicit(t *testing.T) {
	for _, args := range [][]string{
		{"autonext-plan"}, {"autonext-plan", "dispatch", "fixture-sample", "2026-01-01T00:00:00Z", "{}"},
		{"autonext-plan", "review-candidate", "../file", "2026-01-01T00:00:00Z", "{}"},
		{"autonext-plan", "review-candidate", "fixture-sample", "now", "{}"},
	} {
		transport := &countPlanTransport{}
		var out, diagnostic bytes.Buffer
		code := runAt(args, &out, &diagnostic, func(string) string { return "" }, time.Now, &http.Client{Transport: transport})
		if code != exitUsage || out.Len() != 0 || transport.calls != 0 {
			t.Fatalf("usage expected, code=%d out=%s calls=%d", code, &out, transport.calls)
		}
	}
}
