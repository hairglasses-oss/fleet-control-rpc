package api

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

// feedSession is one row of GET /v1/sessions: a session a host relay last
// reported, with the host it is on and whether that host's list is stale.
type feedSession struct {
	Hid          string `json:"hid"`
	RegistryName string `json:"registry_name"`
	SessionID    string `json:"session_id"`
	Name         string `json:"name,omitempty"`
	NameSource   string `json:"name_source,omitempty"`
	Tool         string `json:"tool"`
	Kind         string `json:"kind,omitempty"`
	Status       string `json:"status,omitempty"`
	Cwd          string `json:"cwd,omitempty"`
	Pid          int    `json:"pid,omitempty"`
	Tmux         string `json:"tmux,omitempty"`
	JobID        string `json:"job_id,omitempty"`
	Inbox        string `json:"inbox"` // uds | tmux | none, never a path
	// Stale is true when the host's whole list is older than its freshness
	// limit (or was never received): the row is the last report, not live.
	Stale      bool      `json:"stale"`
	ObservedAt time.Time `json:"observed_at"` // when the relay last saw this session
	// Attach is the ssh line a person would use; null when the row carries no
	// tmux pane or the host has no name to ssh to.
	Attach *string `json:"attach"`
}

// feedHost is one host's list status; a host with no rows still appears, so a
// silent or stale relay is visible rather than absent.
type feedHost struct {
	Hid          string     `json:"hid"`
	RegistryName string     `json:"registry_name"`
	Stale        bool       `json:"stale"`
	ObservedAt   *time.Time `json:"observed_at"` // newest session seen_at; null with no rows
	Sessions     int        `json:"sessions"`
}

type sessionsFeedDoc struct {
	Schema        string        `json:"schema"`
	GeneratedAt   time.Time     `json:"generated_at"`
	HostsTotal    int           `json:"hosts_total"`
	HostsStale    int           `json:"hosts_stale"`
	SessionsTotal int           `json:"sessions_total"`
	SessionsLive  int           `json:"sessions_live"` // rows from non-stale lists only
	Hosts         []feedHost    `json:"hosts"`
	Sessions      []feedSession `json:"sessions"`
	Note          string        `json:"note"`
}

const sessionsFeedNote = "rows are what each host relay last reported; stale rows are kept and marked, never counted in sessions_live; " +
	"totals count what the filters select; an empty stale host means the controller holds no live list for it, not that it runs nothing"

// attachLine is the ssh+tmux line that attaches to a session, worded as the
// mesh tool fleet_attach_hint words it (internal/mesh/mcp AttachHint): the tmux
// field is "[socket@]session[:window.pane]". Nil when there is nothing to
// attach to.
func attachLine(alias string, se model.Session) *string {
	if alias == "" || se.Tmux == "" {
		return nil
	}
	sock, target := discover.SplitTmuxTarget(se.Tmux)
	tsess := target
	if i := strings.Index(target, ":"); i > 0 {
		tsess = target[:i]
	}
	cmd := "tmux attach -t " + attachQuote(tsess)
	if sock != "" {
		cmd = "tmux -L " + attachQuote(sock) + " attach -t " + attachQuote(tsess)
	}
	line := "ssh -t " + alias + " " + cmd
	return &line
}

// attachQuote is the mesh package's shellQuote (unexported there).
func attachQuote(s string) string {
	if strings.IndexFunc(s, func(r rune) bool {
		return !(r == '-' || r == '_' || r == '.' || r == ':' || r == '@' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// feedFilter is the parsed query of GET /v1/sessions.
type feedFilter struct {
	hid, tool string
	stale     *bool
}

func parseFeedFilter(r *http.Request) (feedFilter, string) {
	var f feedFilter
	if bad := unknownParam(r, "hid", "tool", "stale"); bad != "" {
		return f, bad
	}
	q := r.URL.Query()
	for _, k := range []string{"hid", "tool"} {
		if vs, ok := q[k]; ok && (len(vs) != 1 || strings.TrimSpace(vs[0]) == "") {
			return f, k + " must be one non-empty value"
		}
	}
	f.hid, f.tool = strings.TrimSpace(q.Get("hid")), strings.TrimSpace(q.Get("tool"))
	if vs, ok := q["stale"]; ok {
		if len(vs) != 1 {
			return f, "stale must be 1 or 0"
		}
		switch vs[0] {
		case "0":
			v := false
			f.stale = &v
		case "1":
			v := true
			f.stale = &v
		default:
			return f, "stale must be 1 or 0"
		}
	}
	return f, ""
}

// handleSessions merges every host's last session list into one feed. It reads
// only.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	f, bad := parseFeedFilter(r)
	if bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	ctx := r.Context()
	now := s.now()
	if f.hid != "" {
		f.hid = s.canonicalHostHid(ctx, f.hid)
	}
	snaps, err := s.visibleSnapshots(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Host.Hid < snaps[j].Host.Hid })
	lists, err := s.loadSessionLists(ctx, snaps, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	doc := sessionsFeedDoc{
		Schema: model.SchemaSessions, GeneratedAt: now.UTC(), Note: sessionsFeedNote,
		Hosts: []feedHost{}, Sessions: []feedSession{},
	}
	for _, sn := range snaps {
		h := sn.Host
		l := lists[h.Hid]
		if (f.hid != "" && f.hid != h.Hid) || (f.stale != nil && *f.stale != l.Stale) {
			continue
		}
		rows := append([]model.Session(nil), l.Rows...)
		sort.Slice(rows, func(i, j int) bool { return rows[i].SessionID < rows[j].SessionID })
		alias := hostAlias(h)
		fh := feedHost{Hid: h.Hid, RegistryName: h.RegistryName, Stale: l.Stale}
		for _, se := range rows {
			if f.tool != "" && !strings.EqualFold(se.Tool, f.tool) {
				continue
			}
			fh.Sessions++
			if fh.ObservedAt == nil || se.SeenAt.After(*fh.ObservedAt) {
				t := se.SeenAt.UTC()
				fh.ObservedAt = &t
			}
			doc.Sessions = append(doc.Sessions, feedSession{
				Hid: h.Hid, RegistryName: h.RegistryName, SessionID: se.SessionID, Name: se.Name,
				NameSource: se.NameSource, Tool: se.Tool, Kind: se.Kind, Status: se.Status, Cwd: se.Cwd,
				Pid: se.Pid, Tmux: se.Tmux, JobID: se.JobID, Inbox: inboxEnum(se.Inbox),
				Stale: l.Stale, ObservedAt: se.SeenAt.UTC(), Attach: attachLine(alias, se),
			})
			if !l.Stale {
				doc.SessionsLive++
			}
		}
		doc.Hosts = append(doc.Hosts, fh)
		if l.Stale {
			doc.HostsStale++
		}
	}
	doc.HostsTotal = len(doc.Hosts)
	doc.SessionsTotal = len(doc.Sessions)
	writeJSON(w, http.StatusOK, doc)
}
