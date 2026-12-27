package model

import "time"

// SessMemSample is one host's per-session memory reading for one tool:
// the size in MiB of each session's process tree (Pss, or RSS when basis is
// rss), largest first. Built by internal/controller/store/sessmem.go from the
// sessmem.* probe facts (internal/probe/sessmem.go).
type SessMemSample struct {
	Hid   string
	At    time.Time
	Tool  string
	N     int   // sessions the host counted (MiB may be capped shorter)
	MiB   []int // per-session sizes
	Basis string
}
