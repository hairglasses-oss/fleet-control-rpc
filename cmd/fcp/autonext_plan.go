package main

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"time"
)

const candidateReview = "review-candidate"

var fixtureID = regexp.MustCompile(`^fixture-[a-z0-9][a-z0-9-]{0,47}$`)

type candidatePlan struct {
	Decision string  `json:"decision"`
	Action   *string `json:"action"`
}

func fixtureFields(raw string) (map[string]string, bool) {
	if len(raw) > 4096 {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]string)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil, false
		}
		var value string
		if _, exists := fields[name]; exists || dec.Decode(&value) != nil || value == "" {
			return nil, false
		}
		fields[name] = value
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, false
	}
	_, err := dec.Token()
	if err != io.EOF || len(fields) != 8 {
		return nil, false
	}
	for _, key := range []string{"schema", "candidate", "intent", "eligibility", "state", "hold", "last_tick_at", "expires_at"} {
		if _, ok := fields[key]; !ok {
			return nil, false
		}
	}
	return fields, true
}

func selectCandidate(candidate, raw string, asOf time.Time) candidatePlan {
	unknown := candidatePlan{Decision: "unknown"}
	declined := candidatePlan{Decision: "ineligible"}
	fields, ok := fixtureFields(raw)
	if !ok || fields["schema"] != "fcp.candidate-review-fixture/v1" || !fixtureID.MatchString(fields["candidate"]) {
		return unknown
	}
	tick, tickErr := time.Parse(time.RFC3339, fields["last_tick_at"])
	expiry, expiryErr := time.Parse(time.RFC3339, fields["expires_at"])
	if tickErr != nil || expiryErr != nil || tick.After(asOf) || !tick.Before(expiry) {
		return unknown
	}
	if fields["candidate"] != candidate || fields["intent"] != candidateReview || !asOf.Before(expiry) || asOf.Sub(tick) > stallAfter {
		return declined
	}
	if fields["eligibility"] == "ineligible" || fields["state"] == "off" || fields["state"] == "holding" || fields["hold"] == "held" {
		return declined
	}
	if fields["eligibility"] != "eligible" || fields["state"] != "armed" || fields["hold"] != "clear" {
		return unknown
	}
	action := candidateReview
	return candidatePlan{Decision: "selected", Action: &action}
}

func cmdAutonextPlan(c *cli, args []string) error {
	if len(args) != 4 || args[0] != candidateReview || !fixtureID.MatchString(args[1]) || len(args[2]) > 40 {
		return usageErr("autonext-plan requires review-candidate, a fixture ID, an RFC3339 evaluation time and inline fixture JSON")
	}
	asOf, err := time.Parse(time.RFC3339, args[2])
	if err != nil {
		return usageErr("invalid fixture evaluation time")
	}
	plan := selectCandidate(args[1], args[3], asOf)
	if err := json.NewEncoder(c.stdout).Encode(plan); err != nil {
		return &exitErr{code: exitUnknown, msg: "could not write fixture decision"}
	}
	if plan.Decision == "unknown" {
		return &exitErr{code: exitUnknown, msg: "UNKNOWN candidate review fixture"}
	}
	return nil
}
