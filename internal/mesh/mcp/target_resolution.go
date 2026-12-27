package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// fetchAgentSnapshot performs one GET, never a send or a discovery refresh.
// Old relays still list rows, with UNKNOWN freshness rather than invented proof.
func (m *Mesh) fetchAgentSnapshot(ctx context.Context, host string) (string, discover.Report, *relay.DiscoverySnapshot, error) {
	canon, addr, err := m.peer(ctx, host)
	if err != nil {
		return host, discover.Report{}, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/sessions", nil)
	if err != nil {
		return canon, discover.Report{}, nil, err
	}
	resp, err := m.client().Do(req)
	if err != nil {
		return canon, discover.Report{}, nil, err
	}
	defer resp.Body.Close()
	var snapshot struct {
		discover.Report
		Discovery *relay.DiscoverySnapshot `json:"discovery"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(b) > 4<<20 || resp.StatusCode != http.StatusOK || json.Unmarshal(b, &snapshot) != nil {
		return canon, discover.Report{}, nil, fmt.Errorf("relay sessions snapshot unavailable or invalid (HTTP %d)", resp.StatusCode)
	}
	hostMatches := snapshot.Host != "" && strings.EqualFold(discover.ShortHost(snapshot.Host), discover.ShortHost(canon))
	if !hostMatches && snapshot.Host != "" {
		// A registered/configured alias may have a different display host. It
		// must resolve to this exact relay endpoint, never another peer's rows.
		_, reportedAddr, resolveErr := m.peer(ctx, snapshot.Host)
		hostMatches = resolveErr == nil && reportedAddr == addr
	}
	if snapshot.Schema != discover.Schema || !hostMatches {
		return canon, discover.Report{}, nil, fmt.Errorf("relay sessions snapshot schema or host does not match requested peer")
	}
	diagnostic := relay.DiscoverySnapshot{Source: "unknown", State: "unknown", ObservedAt: snapshot.ObservedAt}
	if remote := snapshot.Discovery; remote != nil && remote.Source == "local_discovery_cache" && remote.ObservedAt.Equal(snapshot.ObservedAt) {
		diagnostic = *remote
		scan := safeScan(&relay.ScanHealth{State: diagnostic.State, ObservedAt: diagnostic.ObservedAt, Issues: diagnostic.Issues}, time.Now(), diagnostic.StaleAfterS)
		diagnostic.State, diagnostic.Issues = scan.State, scan.Issues
		switch diagnostic.State {
		case "success", "partial", "stale", "unknown":
		default:
			diagnostic.State = "unknown"
		}
		now := time.Now()
		switch {
		case !validDiagnosticWindow(diagnostic.StaleAfterS) || !diagnosticTimeValid(&diagnostic.ObservedAt, now):
			diagnostic.State = "unknown"
		case now.Sub(diagnostic.ObservedAt) > time.Duration(diagnostic.StaleAfterS)*time.Second:
			diagnostic.State = "stale"
		case len(snapshot.Errors) > 0 && diagnostic.State == "success":
			diagnostic.State = "partial"
		}
	}
	return canon, snapshot.Report, &diagnostic, nil
}
