package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ---- drain / undrain ----

type hostStateDoc struct {
	Hosts []struct {
		Hid         string `json:"hid"`
		State       string `json:"state"`
		StateReason string `json:"state_reason"`
		StateSince  string `json:"state_since"`
	} `json:"hosts"`
}

func printHostState(c *cli, r *reply) error {
	if c.emitJSON(r) {
		return nil
	}
	var d hostStateDoc
	if err := r.decode(&d); err != nil {
		return err
	}
	if len(d.Hosts) == 0 {
		return &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: reply names no host"}
	}
	h := d.Hosts[0]
	fmt.Fprintf(c.stdout, "host %s: %s (reason: %s, since %s)\n", qs(h.Hid), qs(h.State), qs(h.StateReason), qs(h.StateSince))
	return nil
}

// hostPath builds /v1/hosts/{hid}/<verb>. Outside --dry-run-local the name is first
// resolved through GET /v1/resolve so that node-1 and the canonical id both work; in
// --dry-run-local no request is made, so the name is shown as typed.
func (c *cli) hostPath(name, verb string, dryLocal bool) (string, error) {
	hid := name
	if !dryLocal {
		h, err := c.resolveHost(name)
		if err != nil {
			return "", err
		}
		hid = h
	}
	return "/v1/hosts/" + url.PathEscape(hid) + "/" + verb, nil
}

func cmdDrain(c *cli, args []string) error {
	fs := newFlagSet("drain", c.stderr)
	c.globalFlags(fs)
	reason := fs.String("reason", "drained via fcp", "why (required by the controller, at most 200 characters)")
	noNotify := fs.Bool("no-notify", false, "do not message the host's sessions")
	dry := fs.Bool("dry-run-local", false, "print the request, send nothing")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr("usage: fcp drain HOST [--reason R] [--no-notify] [--dry-run-local]")
	}
	path, err := c.hostPath(pos[0], "drain", *dry)
	if err != nil {
		return err
	}
	body := map[string]any{"reason": *reason}
	if *noNotify {
		body["notify"] = false
	}
	r, err := c.mutate(http.MethodPost, path, body, *dry)
	if err != nil || r == nil {
		return err
	}
	return printHostState(c, r)
}

func cmdUndrain(c *cli, args []string) error {
	fs := newFlagSet("undrain", c.stderr)
	c.globalFlags(fs)
	dry := fs.Bool("dry-run-local", false, "print the request, send nothing")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr("usage: fcp undrain HOST [--dry-run-local]")
	}
	path, err := c.hostPath(pos[0], "undrain", *dry)
	if err != nil {
		return err
	}
	r, err := c.mutate(http.MethodPost, path, nil, *dry)
	if err != nil || r == nil {
		return err
	}
	return printHostState(c, r)
}

// ---- placements ----

type placementDoc struct {
	PlacementID string  `json:"placement_id"`
	Kind        string  `json:"kind"`
	State       string  `json:"state"`
	Reason      string  `json:"reason"`
	Hid         string  `json:"hid"`
	Unit        string  `json:"unit"`
	Attach      string  `json:"attach"`
	AttachHint  string  `json:"attach_hint"`
	CreatedAt   string  `json:"created_at"`
	StartedAt   *string `json:"started_at"`
	Request     struct {
		Profile string            `json:"profile"`
		Classes map[string]string `json:"classes"`
	} `json:"request"`
	Queue *struct {
		Attempts    *int   `json:"attempts"`
		Deadline    string `json:"deadline"`
		LastReason  string `json:"last_reason"`
		EndedReason string `json:"ended_reason"`
	} `json:"queue"`
	Stop *struct {
		State       string `json:"state"`
		GraceS      *int   `json:"grace_s"`
		Reason      string `json:"reason"`
		RequestedBy string `json:"requested_by"`
		DeadlineAt  string `json:"deadline_at"`
	} `json:"stop"`
}

func classesCell(m map[string]string) string {
	if len(m) == 0 {
		return unknown
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for i, k := range ks {
		ks[i] = k + "=" + m[k]
	}
	return strings.Join(ks, ",")
}

func printPlacement(c *cli, r *reply) error {
	if c.emitJSON(r) {
		return nil
	}
	var p placementDoc
	if err := r.decode(&p); err != nil {
		return err
	}
	w := c.stdout
	fmt.Fprintln(w, "placement: "+qs(p.PlacementID))
	fmt.Fprintln(w, "kind:      "+qs(p.Kind))
	fmt.Fprintln(w, "state:     "+qs(p.State))
	if p.Reason != "" {
		fmt.Fprintln(w, "reason:    "+qs(p.Reason))
	}
	fmt.Fprintln(w, "host:      "+qs(p.Hid))
	if p.Unit != "" {
		fmt.Fprintln(w, "unit:      "+qs(p.Unit))
	}
	if a := firstNonEmpty(p.Attach, p.AttachHint); a != "" {
		fmt.Fprintln(w, "attach:    "+qs(a))
	}
	fmt.Fprintln(w, "classes:   "+classesCell(p.Request.Classes))
	fmt.Fprintln(w, "created:   "+qs(p.CreatedAt))
	if p.StartedAt != nil {
		fmt.Fprintln(w, "started:   "+qs(*p.StartedAt))
	}
	if q := p.Queue; q != nil {
		fmt.Fprintf(w, "queue:     attempts %s, deadline %s, last reason %s\n", qi(q.Attempts), qs(q.Deadline), qs(q.LastReason))
	}
	if s := p.Stop; s != nil {
		fmt.Fprintf(w, "stop:      %s (grace %ss, by %s, deadline %s)\n", qs(s.State), qi(s.GraceS), qs(s.RequestedBy), qs(s.DeadlineAt))
	}
	return nil
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func cmdPlacements(c *cli, args []string) error {
	fs := newFlagSet("placements", c.stderr)
	c.globalFlags(fs)
	state := fs.String("state", "", "comma-separated states, e.g. QUEUED,RUNNING")
	limit := fs.String("limit", "", "at most this many (controller default 100, max 500)")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("placements takes no arguments (use: fcp placement ID)")
	}
	var (
		r *reply
	)
	if c.grpc {
		r, err = c.grpcListPlacements(*state, *limit)
	} else {
		q := url.Values{}
		if *state != "" {
			q.Set("state", *state)
		}
		if *limit != "" {
			q.Set("limit", *limit)
		}
		r, err = c.get("/v1/placements", q)
	}
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d struct {
		Placements []placementDoc `json:"placements"`
	}
	if err := r.decode(&d); err != nil {
		return err
	}
	tw := table(c.stdout)
	row(tw, "ID", "KIND", "STATE", "HOST", "CLASSES", "CREATED", "REASON")
	for _, p := range d.Placements {
		row(tw, qs(p.PlacementID), qs(p.Kind), qs(p.State), qs(p.Hid), classesCell(p.Request.Classes), qs(p.CreatedAt), qs(p.Reason))
	}
	return tw.Flush()
}

func idArg(fs interface{ Name() string }, pos []string, extra string) (string, error) {
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return "", usageErr("usage: %s ID%s", fs.Name(), extra)
	}
	return pos[0], nil
}

func cmdPlacement(c *cli, args []string) error {
	fs := newFlagSet("placement", c.stderr)
	c.globalFlags(fs)
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	id, err := idArg(fs, pos, "")
	if err != nil {
		return err
	}
	var r *reply
	if c.grpc {
		r, err = c.grpcGetPlacement(id)
	} else {
		r, err = c.get("/v1/placements/"+url.PathEscape(id), nil)
	}
	if err != nil {
		return err
	}
	return printPlacement(c, r)
}

func cmdStop(c *cli, args []string) error {
	fs := newFlagSet("stop", c.stderr)
	c.globalFlags(fs)
	grace := fs.Int("grace-s", 0, "grace seconds before the kill step (controller: 5..600, default 60)")
	reason := fs.String("reason", "", "why (at most 200 characters)")
	dry := fs.Bool("dry-run-local", false, "print the request, send nothing")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	id, err := idArg(fs, pos, " [--grace-s N] [--reason R] [--dry-run-local]")
	if err != nil {
		return err
	}
	body := map[string]any{}
	fs.Visit(func(f *flagT) {
		switch f.Name {
		case "grace-s":
			body["grace_s"] = *grace
		case "reason":
			body["reason"] = *reason
		}
	})
	r, err := c.mutate(http.MethodPost, "/v1/placements/"+url.PathEscape(id)+"/stop", body, *dry)
	if err != nil || r == nil {
		return err
	}
	return printPlacement(c, r)
}

func cmdCancel(c *cli, args []string) error {
	fs := newFlagSet("cancel", c.stderr)
	c.globalFlags(fs)
	dry := fs.Bool("dry-run-local", false, "print the request, send nothing")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	id, err := idArg(fs, pos, " [--dry-run-local]")
	if err != nil {
		return err
	}
	r, err := c.mutate(http.MethodDelete, "/v1/placements/"+url.PathEscape(id), nil, *dry)
	if err != nil || r == nil {
		return err
	}
	return printPlacement(c, r)
}

// ---- run ----

// parseKV reads "k=v,k=v" into a map. An empty string is an empty map.
func parseKV(s string) (map[string]string, error) {
	out := map[string]string{}
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	for _, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(part, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, usageErr("bad class %q (want key=value)", part)
		}
		out[k] = v
	}
	return out, nil
}

// splitScope splits --scope on commas, trimming blanks; empty gives nil.
func splitScope(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cmdRun(c *cli, args []string) error {
	fs := newFlagSet("run", c.stderr)
	c.globalFlags(fs)
	kind := fs.String("kind", "", "job or agent (required)")
	classes := fs.String("classes", "", "required classes, k=v,k=v (for example cpu=std+,host=alwayson)")
	profile := fs.String("profile", "", "workload profile (alternative to --classes)")
	holder := fs.String("holder", "fcp", "session part of the holder; the controller prefixes the caller node")
	maxWait := fs.Int("max-wait-s", 0, "queue for up to this many seconds instead of failing at once")
	preferHid := fs.String("prefer-hid", "", "prefer this host")
	cwd := fs.String("cwd", "", "working directory on the host")
	scope := fs.String("scope", "", "write-scope claim: comma-separated paths this work writes; another holder's overlapping claim refuses the run")
	dryRun := fs.Bool("dry-run", false, "the controller's own dry run: argv built, nothing executed")
	maxRuntime := fs.Duration("max-runtime", 0, "job only: declared runtime ceiling (1m..12h30m); the scope is stopped at it and the job may run before a maintenance window")
	dry := fs.Bool("dry-run-local", false, "print the request, send nothing")
	pos, tail, hasTail, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("unexpected argument %q before --", pos[0])
	}
	if !hasTail || len(tail) == 0 {
		return usageErr("usage: fcp run --kind job|agent --classes k=v,... [flags] -- CMD...")
	}
	if *kind != "job" && *kind != "agent" {
		return usageErr("--kind must be job or agent")
	}
	cl, err := parseKV(*classes)
	if err != nil {
		return err
	}
	if len(cl) == 0 && *profile == "" {
		return usageErr("give --classes or --profile")
	}
	body := map[string]any{"schema": "fleet.run.v1", "kind": *kind, "cmd": tail, "holder": *holder}
	if len(cl) > 0 {
		body["classes"] = cl
	}
	if *profile != "" {
		body["profile"] = *profile
	}
	if *maxWait != 0 {
		body["max_wait_s"] = *maxWait
	}
	if *preferHid != "" {
		body["prefer_hid"] = *preferHid
	}
	if *cwd != "" {
		body["cwd"] = *cwd
	}
	if sc := splitScope(*scope); len(sc) > 0 {
		body["scope"] = sc // the controller validates and normalises
	}
	if *dryRun {
		body["dry_run"] = true
	}
	if *maxRuntime != 0 {
		if *maxRuntime < time.Minute || *maxRuntime%time.Second != 0 {
			return usageErr("--max-runtime must be whole seconds, at least 1m")
		}
		body["max_runtime_s"] = int(*maxRuntime / time.Second) // the controller checks the range and kind
	}
	var r *reply
	if c.grpc {
		r, err = c.grpcRun(body, *dry)
	} else {
		r, err = c.mutate(http.MethodPost, "/v1/run", body, *dry)
	}
	if err != nil || r == nil {
		return err
	}
	return printPlacement(c, r)
}

// ---- halt ----

func cmdHalt(c *cli, args []string) error {
	fs := newFlagSet("halt", c.stderr)
	c.globalFlags(fs)
	ttl := fs.Int("ttl-s", 0, "raise a HALT for this many seconds (60..86400); needs --reason")
	reason := fs.String("reason", "", "why (required to raise)")
	clear := fs.Bool("clear", false, "clear the HALT")
	dry := fs.Bool("dry-run-local", false, "print the request, send nothing")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("halt takes no arguments")
	}
	ttlSet, reasonSet := false, false
	fs.Visit(func(f *flagT) {
		ttlSet = ttlSet || f.Name == "ttl-s"
		reasonSet = reasonSet || f.Name == "reason"
	})
	var r *reply
	switch {
	case *clear && (ttlSet || reasonSet):
		return usageErr("--clear cannot be combined with --ttl-s or --reason")
	case *clear:
		r, err = c.mutate(http.MethodDelete, "/v1/halt", nil, *dry)
	case ttlSet || reasonSet:
		if !ttlSet || !reasonSet {
			return usageErr("raising a HALT needs both --ttl-s and --reason")
		}
		r, err = c.mutate(http.MethodPost, "/v1/halt", map[string]any{"reason": *reason, "ttl_s": *ttl}, *dry)
	default:
		if *dry {
			return usageErr("--dry-run-local applies to raising or clearing a HALT")
		}
		r, err = c.get("/v1/halt", nil)
	}
	if err != nil || r == nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var h haltDoc
	if err := r.decode(&h); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, "halt: "+haltLine(&h, ""))
	return nil
}
