// Package relayrev observes which fleet-mesh build each host's relay runs, so
// /v1/hosts can show relay drift without ssh. The relay serves its build on the
// unauthenticated GET /metrics as fleet_mesh_build_info{revision=...,modified=...}.
package relayrev

import (
	"bufio"
	"errors"
	"io"
	"strconv"
	"strings"
)

// buildInfoMetric is the relay's gauge (internal/mesh/relay/metrics.go).
const buildInfoMetric = "fleet_mesh_build_info"

// Errors ParseBuildInfo returns; the poller maps them to short reasons.
var (
	ErrNoBuildInfo = errors.New("relayrev: no fleet_mesh_build_info line")
	ErrNoRevision  = errors.New("relayrev: build_info has no revision label")
)

// ParseBuildInfo reads a Prometheus text exposition and returns the revision
// and modified labels of the first fleet_mesh_build_info sample. It is
// tolerant: comments, blank lines, other metrics and lines it cannot read are
// skipped, and a sample whose value is not a number is still used (the value
// is always 1). modified is true only for the label value "true".
func ParseBuildInfo(r io.Reader) (revision string, modified bool, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	sawLine := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, buildInfoMetric) {
			continue
		}
		rest := line[len(buildInfoMetric):]
		if !strings.HasPrefix(rest, "{") {
			continue // a longer metric name, or a sample with no labels
		}
		sawLine = true
		labels, ok := parseLabels(rest[1:])
		if !ok {
			continue
		}
		rev := labels["revision"]
		if !validRevision(rev) {
			continue
		}
		return rev, labels["modified"] == "true", nil
	}
	if err := sc.Err(); err != nil {
		return "", false, err
	}
	if sawLine {
		return "", false, ErrNoRevision
	}
	return "", false, ErrNoBuildInfo
}

// parseLabels reads key="value" pairs from s, which starts just after '{' and
// ends at the closing '}'. Values may hold \\, \" and \n escapes.
func parseLabels(s string) (map[string]string, bool) {
	out := map[string]string{}
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			return nil, false // no closing brace
		}
		if s[i] == '}' {
			return out, true
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			return nil, false
		}
		key := strings.TrimSpace(s[i : i+eq])
		i += eq + 1
		if i >= len(s) || s[i] != '"' {
			return nil, false
		}
		end := i + 1
		for end < len(s) && s[end] != '"' {
			if s[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(s) {
			return nil, false
		}
		val, err := strconv.Unquote(s[i : end+1])
		if err != nil {
			val = s[i+1 : end] // exposition escapes are a subset; keep it raw
		}
		out[key] = val
		i = end + 1
	}
}

// maxRevision bounds the revision a relay may report: a full git sha is 40.
const maxRevision = 64

// validRevision accepts 1..64 characters of [0-9A-Za-z._-]. The value is
// remote text that lands in /v1/hosts, so anything else is treated as absent.
func validRevision(r string) bool {
	if r == "" || len(r) > maxRevision {
		return false
	}
	for _, c := range r {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}
