package main

import (
	"fmt"
	"strings"
	"time"
)

// storeBackupV is GET /v1/fleet's store_backup (internal/controller/api/storebackup.go).
// A nil block is unknown: an older controller, or one given no receipt directory.
type storeBackupV struct {
	Backup *receiptV `json:"backup"`
	Drill  *receiptV `json:"drill"`
}

// receiptV holds the fields the one-line summary reads from either block.
type receiptV struct {
	State  string `json:"state"`
	Error  string `json:"error"`
	AgeS   *int64 `json:"age_s"`
	Stale  bool   `json:"stale"`
	SHA256 string `json:"sha256"`
}

// ageText renders seconds compactly: 45s, 12m, 3h, 3d.
func ageText(s int64) string {
	d := time.Duration(s) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", s)
	case d < time.Hour:
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int64(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int64(d/(24*time.Hour)))
}

// receiptText is one block as text. Absent or unreadable is never an age.
func receiptText(r *receiptV, withSHA bool) string {
	if r == nil {
		return unknown
	}
	switch r.State {
	case "observed":
		if r.AgeS == nil {
			return "ERROR observed without age_s"
		}
		s := ageText(*r.AgeS) + " ago"
		if r.Stale {
			s = "STALE " + s
		}
		if withSHA && len(r.SHA256) >= 8 {
			s += " (sha " + clean(r.SHA256[:8]) + ")"
		}
		return s
	case "absent":
		return "ABSENT"
	case "error":
		return "ERROR " + qs(r.Error)
	}
	return "ERROR unknown state " + qs(r.State)
}

// storeBackupLine is the line printed after the fleet tables.
func storeBackupLine(b *storeBackupV) string {
	if b == nil {
		return "store backup: ? (the controller reports no store_backup)"
	}
	if b.Backup == nil && b.Drill == nil {
		return "store backup: ? (the controller has no receipt directory)"
	}
	line := "store backup: " + receiptText(b.Backup, true)
	if b.Drill != nil {
		line += " drill: " + receiptText(b.Drill, false)
	} else {
		line += " drill: " + unknown
	}
	return strings.TrimSpace(line)
}
