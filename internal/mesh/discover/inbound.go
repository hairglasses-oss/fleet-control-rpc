package discover

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Derived crossSessionInbound values. A receiver on "refuse" drops a message
// without telling the sender (case B4), so
// the relay can only report it by reading the same settings the session reads.
const (
	InboundAccept  = "accept"
	InboundHold    = "hold"
	InboundRefuse  = "refuse"
	InboundUnknown = "unknown" // no value applies, or a layer that could decide it was unreadable
	InboundHTTP    = "http"
)

// Settings layers, in the order Claude Code consults them.
const (
	InboundSourceManaged = "managed"
	InboundSourceFlag    = "flag"
	InboundSourceUser    = "user"
	InboundSourceProject = "project"
	InboundSourceLocal   = "local"
)

// DefaultManagedSettings is the Linux managed-settings path.
const DefaultManagedSettings = "/etc/claude-code/managed-settings.json"

// ReasonCodexNoInbound is the reason on every Codex row: a tmux composer has
// no inbound control to read.
const ReasonCodexNoInbound = "codex-tmux-no-inbound-control"

const ReasonAgyNoInbound = "agy-tmux-no-inbound-control"

const inboundMaxFile = 4 << 20

// InboundOptions names the settings files that do not depend on the session.
type InboundOptions struct {
	ManagedSettings string // default DefaultManagedSettings
	UserSettings    string // default: settings.json beside the registry dir
	Proc            Proc
}

// Inbound is the derived value for one session.
type Inbound struct {
	Value  string // accept | hold | refuse | unknown
	Source string // layer that decided it; empty when unknown
	Reason string
}

type layerState int

const (
	layerAbsent     layerState = iota // file or key missing
	layerValue                        // one of accept, hold, refuse
	layerInvalid                      // key present with an unrecognized value
	layerUnreadable                   // could not be read or parsed
)

type layer struct {
	name  string
	state layerState
	value string
	why   string
}

// inboundDeriver caches file reads across the sessions of one scan. It reads
// only the crossSessionInbound key and never the environment.
type inboundDeriver struct {
	o     InboundOptions
	cache map[string]layer
}

func newInboundDeriver(o InboundOptions) *inboundDeriver {
	if o.ManagedSettings == "" {
		o.ManagedSettings = DefaultManagedSettings
	}
	if o.Proc.Root == "" {
		o.Proc.Root = "/proc"
	}
	return &inboundDeriver{o: o, cache: map[string]layer{}}
}

// DeriveInbound returns the crossSessionInbound value the session pid (started
// in cwd) is running with, as far as the files on disk can say.
func DeriveInbound(o InboundOptions, pid int, cwd string) Inbound {
	return newInboundDeriver(o).derive(pid, cwd)
}

func inboundRank(v string) int {
	switch v {
	case InboundAccept:
		return 1
	case InboundHold:
		return 2
	case InboundRefuse:
		return 3
	}
	return 0
}

func (d *inboundDeriver) derive(pid int, cwd string) Inbound {
	trusted := []layer{
		d.file(InboundSourceManaged, d.o.ManagedSettings),
		d.flag(pid, cwd),
		d.file(InboundSourceUser, d.o.UserSettings),
	}
	scoped := []layer{{name: InboundSourceProject}, {name: InboundSourceLocal}}
	if cwd != "" {
		scoped[0] = d.file(InboundSourceProject, filepath.Join(cwd, ".claude", "settings.json"))
		scoped[1] = d.file(InboundSourceLocal, filepath.Join(cwd, ".claude", "settings.local.json"))
	}
	if trusted[0].state == layerInvalid {
		return Inbound{Value: InboundRefuse, Source: InboundSourceManaged, Reason: "unrecognized value in managed settings is treated as refuse"}
	}

	// Trusted layers: the first value found applies.
	val, src, at := "", "", -1
	for i, l := range trusted {
		if l.state == layerValue {
			val, src, at = l.value, l.name, i
			break
		}
	}
	// A project or local value applies only when it is stricter; with no
	// trusted value a hold or refuse still applies, an accept does not.
	for _, l := range scoped {
		if l.state == layerValue && l.value != InboundAccept && inboundRank(l.value) > inboundRank(val) {
			val, src, at = l.value, l.name, -1
		}
	}
	reason := ""
	if val != "" {
		reason = "crossSessionInbound=" + val + " in " + src + " settings"
	}
	// An unrecognized value outside managed settings holds inbound messages
	// even when a layer above it says accept; a refuse elsewhere still applies.
	if val != InboundRefuse {
		for _, l := range append(trusted[1:], scoped...) {
			if l.state == layerInvalid {
				val, src, at = InboundHold, l.name, -1
				reason = "unrecognized value in " + l.name + " settings (" + l.why + "): inbound is held"
				break
			}
		}
	}

	var unread []string
	outranks := false
	for i, l := range append(trusted, scoped...) {
		if l.state != layerUnreadable {
			continue
		}
		unread = append(unread, l.name+" ("+l.why+")")
		if i < len(trusted) && (at < 0 || i < at) {
			outranks = true
		}
	}
	if len(unread) > 0 {
		// A refuse stands unless an unreadable layer could override it: a
		// project or local refuse always applies, a trusted one only when
		// nothing above it is unreadable.
		final := val == InboundRefuse && (src == InboundSourceProject || src == InboundSourceLocal || !outranks)
		if !final {
			return Inbound{Value: InboundUnknown, Reason: "cannot read " + strings.Join(unread, ", ")}
		}
	}
	if val == "" {
		return Inbound{Value: InboundUnknown, Reason: "no value in managed, --settings, user, project or local settings; Claude Code decides per message from the two sessions' permission modes"}
	}
	return Inbound{Value: val, Source: src, Reason: reason}
}

// file reads one settings file. A missing file is absent, not unreadable.
func (d *inboundDeriver) file(name, path string) layer {
	if path == "" {
		return layer{name: name}
	}
	if l, ok := d.cache[path]; ok {
		l.name = name
		return l
	}
	l := readInboundFile(name, path)
	d.cache[path] = l
	return l
}

func readInboundFile(name, path string) layer {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return layer{name: name}
		}
		return layer{name: name, state: layerUnreadable, why: errKind(err)}
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, inboundMaxFile+1))
	if err != nil {
		return layer{name: name, state: layerUnreadable, why: errKind(err)}
	}
	if len(b) > inboundMaxFile {
		return layer{name: name, state: layerUnreadable, why: "larger than 4 MiB"}
	}
	return parseInbound(name, b)
}

// parseInbound keeps one key of a settings document and nothing else.
func parseInbound(name string, b []byte) layer {
	var doc struct {
		V *json.RawMessage `json:"crossSessionInbound"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return layer{name: name, state: layerUnreadable, why: "not a JSON object"}
	}
	if doc.V == nil {
		return layer{name: name}
	}
	var s string
	if err := json.Unmarshal(*doc.V, &s); err != nil {
		return layer{name: name, state: layerInvalid, why: "not a string"}
	}
	switch s {
	case InboundAccept, InboundHold, InboundRefuse:
		return layer{name: name, state: layerValue, value: s}
	}
	return layer{name: name, state: layerInvalid, why: "not accept, hold or refuse"}
}

// flag reads the session's own --settings argument: inline JSON or a file.
func (d *inboundDeriver) flag(pid int, cwd string) layer {
	const name = InboundSourceFlag
	argv, err := d.o.Proc.Cmdline(pid)
	if err != nil {
		return layer{name: name, state: layerUnreadable, why: "cmdline: " + errKind(err)}
	}
	val, found := "", false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if a == "--settings" {
			if i+1 >= len(argv) {
				return layer{name: name, state: layerUnreadable, why: "--settings without a value"}
			}
			val, found = argv[i+1], true
			i++
			continue
		}
		if v, ok := strings.CutPrefix(a, "--settings="); ok {
			val, found = v, true
		}
	}
	if !found {
		return layer{name: name}
	}
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, "{") {
		return parseInbound(name, []byte(val))
	}
	if val == "" {
		return layer{name: name, state: layerUnreadable, why: "empty --settings value"}
	}
	if !filepath.IsAbs(val) {
		base, cerr := d.o.Proc.Cwd(pid)
		if cerr != nil || base == "" {
			base = cwd
		}
		if base == "" {
			return layer{name: name, state: layerUnreadable, why: "relative --settings path and no cwd"}
		}
		val = filepath.Join(base, val)
	}
	l := d.file(name, val)
	if l.state == layerAbsent {
		if _, serr := os.Stat(val); errors.Is(serr, os.ErrNotExist) {
			// The session was started with a file that is gone now.
			return layer{name: name, state: layerUnreadable, why: "--settings file no longer exists"}
		}
	}
	return l
}

// errKind names an error without its path, so a reason never carries one.
func errKind(err error) string {
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrNotExist), errors.Is(err, errNoProc):
		return "not found"
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return "read error"
}
