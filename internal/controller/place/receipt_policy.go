package place

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// ReceiptPolicy widens what ReadReceiptPolicy accepts. The zero value is the
// design's rule: only verdict PASS with exit 0.
type ReceiptPolicy struct {
	// AdmitS6Only accepts a verdict MISMATCH exit 1 receipt whose every
	// MISMATCH row belongs to the boot chain: the S6a/S6b/S6c checks and the
	// T6a/T6b/T6c apply targets that install them. An operator
	// decision; default off.
	AdmitS6Only bool
	// HeadKnown, when set, must report that a receipt's repo_head is a landed
	// fleet-host commit. It runs only for a receipt that is otherwise
	// admissible; an error refuses (fail closed). Nil skips the check, leaving
	// the shape-only provenance rule.
	HeadKnown func(head string) (bool, error)
}

var (
	hex40 = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// dnsName is the character set of a MagicDNS name as fleet-host-verify
	// records it; shape only, the name is not resolved.
	dnsName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// checkProvenance is the rule for an otherwise admissible receipt: it must
// name the fleet-host commit that produced it (repo_head, 40 hex; "UNKNOWN" is
// refused), the probe it streamed (probe_sha256, 64 hex) and the MagicDNS name
// it probed (magicdns). These keys are part of fleet-host-verify/v1;
// a receipt written by hand or by a
// fixture that omits them cannot admit a host. With pol.HeadKnown set,
// repo_head must also be a landed fleet-host commit. "" means it passes.
func checkProvenance(obj map[string]any, pol ReceiptPolicy) string {
	head, _ := obj["repo_head"].(string)
	probe, _ := obj["probe_sha256"].(string)
	dns, _ := obj["magicdns"].(string)
	switch {
	case head == "UNKNOWN":
		return "repo_head UNKNOWN"
	case !hex40.MatchString(head):
		return "repo_head missing or not a 40-hex commit"
	case !hex64.MatchString(probe):
		return "probe_sha256 missing or not 64 hex"
	case len(dns) > 253 || !dnsName.MatchString(dns):
		return "magicdns missing or not a host name"
	}
	if pol.HeadKnown != nil {
		ok, err := pol.HeadKnown(head)
		if err != nil {
			return fmt.Sprintf("repo_head %s could not be checked: %v", head[:12], err)
		}
		if !ok {
			return fmt.Sprintf("repo_head %s is not a landed fleet-host commit", head[:12])
		}
	}
	return ""
}

// bootChainGroup matches the first dot segment of a row id that belongs to
// the boot chain: S6, S6a..S6z, T6, T6a..T6z. "S60" or "S16" do not match.
var bootChainGroup = regexp.MustCompile(`^[ST]6[a-z]?$`)

// bootChainOnly splits the MISMATCH rows of a receipt into boot-chain rows
// (waived) and the rest (outside). It returns an error, which refuses the
// waiver, when it cannot establish that the split is complete: rows missing
// or unreadable, any UNKNOWN row, counts.unknown not 0, counts.mismatch not
// equal to the MISMATCH rows found, or no MISMATCH row at all.
func bootChainOnly(obj map[string]any) (waived, outside []string, err error) {
	counts, ok := obj["counts"].(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("counts missing")
	}
	num := func(k string) (string, error) {
		v, ok := counts[k].(json.Number)
		if !ok {
			return "", fmt.Errorf("counts.%s is not a number", k)
		}
		return v.String(), nil
	}
	unknown, err := num("unknown")
	if err != nil {
		return nil, nil, err
	}
	if unknown != "0" {
		return nil, nil, fmt.Errorf("counts.unknown=%s", unknown)
	}
	mismatch, err := num("mismatch")
	if err != nil {
		return nil, nil, err
	}
	rows, ok := obj["rows"].([]any)
	if !ok {
		return nil, nil, fmt.Errorf("rows missing")
	}
	for i, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("row %d is not an object", i)
		}
		id, ok1 := m["id"].(string)
		status, ok2 := m["status"].(string)
		if !ok1 || !ok2 || id == "" {
			return nil, nil, fmt.Errorf("row %d has no id or status", i)
		}
		switch status {
		case "UNKNOWN":
			return nil, nil, fmt.Errorf("row %s status UNKNOWN", id)
		case "MISMATCH":
			group, _, _ := strings.Cut(id, ".")
			if bootChainGroup.MatchString(group) {
				waived = append(waived, id)
			} else {
				outside = append(outside, id)
			}
		}
	}
	n := len(waived) + len(outside)
	if n == 0 {
		return nil, nil, fmt.Errorf("verdict MISMATCH with no MISMATCH rows")
	}
	if mismatch != fmt.Sprint(n) {
		return nil, nil, fmt.Errorf("counts.mismatch=%s but %d MISMATCH rows", mismatch, n)
	}
	return waived, outside, nil
}

// passContradiction returns a reason when a receipt that claims PASS exit 0
// carries evidence against it: a MISMATCH or UNKNOWN row, or a non-zero
// counts.mismatch or counts.unknown. fleet-host-verify writes PASS only when
// every row is MATCH, so such a receipt had its verdict changed after the
// probe ran; the digest does not catch that, because it is unkeyed and whoever
// rewrites the verdict can recompute it. It returns "" when nothing in the
// receipt contradicts the verdict. Absent counts or rows are not a
// contradiction here: the other checks decide those.
func passContradiction(obj map[string]any) string {
	if counts, ok := obj["counts"].(map[string]any); ok {
		for _, k := range []string{"mismatch", "unknown"} {
			if v, ok := counts[k].(json.Number); ok && v.String() != "0" {
				return fmt.Sprintf("counts.%s=%s", k, v.String())
			}
		}
	}
	rows, ok := obj["rows"].([]any)
	if !ok {
		return ""
	}
	var bad []string
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		status, _ := m["status"].(string)
		if status != "MISMATCH" && status != "UNKNOWN" {
			continue
		}
		id, _ := m["id"].(string)
		if id == "" {
			id = "(no id)"
		}
		bad = append(bad, id+" "+status)
	}
	if len(bad) == 0 {
		return ""
	}
	return fmt.Sprintf("%d rows not MATCH: %s", len(bad), idList(bad, 3))
}

// countsNote renders the receipt's own counts, so a waiver refusal that names
// only the first reason (counts.unknown=2) does not read as "2 rows from
// placeable" when 63 rows mismatch. It renders "" when counts is unreadable;
// the refusal reason already says so.
func countsNote(obj map[string]any) string {
	counts, ok := obj["counts"].(map[string]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, k := range []string{"match", "mismatch", "unknown"} {
		if v, ok := counts[k].(json.Number); ok {
			parts = append(parts, k+"="+v.String())
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (receipt counts: " + strings.Join(parts, ", ") + ")"
}

// idList renders at most n ids, then "+k more".
func idList(ids []string, n int) string {
	if len(ids) <= n {
		return strings.Join(ids, ", ")
	}
	return strings.Join(ids[:n], ", ") + fmt.Sprintf(", +%d more", len(ids)-n)
}
