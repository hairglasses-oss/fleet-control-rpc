package api

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// GET /v1/accounting/reconcile: the reconciliation gate. Every final
// provider spend reading in the window is compared with its independent
// valuation (internal/accounting/prices.go). The gate passes only when at least
// one reading was checked and none fell outside the tolerance; readings that
// cannot be checked (Codex, unpriced model, web search, older rows) are counted
// by basis and never count as a pass.

// SpendCheckReader is implemented by a store that keeps spend checks.
type SpendCheckReader interface {
	SpendChecks(ctx context.Context, since time.Time) ([]model.SpendCheckRow, error)
}

// SchemaSpendReconcile names the document shape.
const SchemaSpendReconcile = "fleet.spend-reconcile.v1"

const (
	reconcileDefaultWindow = 7 * 24 * time.Hour
	reconcileMaxWindow     = 90 * 24 * time.Hour
	reconcileMaxRows       = 200
	reconcileNote          = "every dollar here is an estimate, not an invoice: Claude reports its client's list-price valuation (costBasis list) and Codex its own estimatedUsageUsdMicros; the check recomputes Claude results from their modelUsage token counts and the price table; Codex reports have no token breakdown and are never checked"

	GatePass    = "PASS"
	GateFail    = "FAIL"
	GateUnknown = "UNKNOWN"
)

type reconcileRow struct {
	PlacementID  string    `json:"placement_id"`
	Provider     string    `json:"provider"`
	AccountSlot  string    `json:"account_slot"`
	ObservedAt   time.Time `json:"observed_at"`
	ReportedUSD  *float64  `json:"reported_usd"`
	CheckUSD     *float64  `json:"check_usd"`
	DeltaPct     *float64  `json:"delta_pct"`
	Basis        string    `json:"check_basis"`
	PriceVersion *string   `json:"price_version"`
	Verdict      string    `json:"verdict"`
}

type reconcileGate struct {
	Verdict   string         `json:"verdict"`
	Readings  int            `json:"readings"`
	Checked   int            `json:"checked"`
	Within    int            `json:"within"`
	Outside   int            `json:"outside"`
	Unchecked map[string]int `json:"unchecked_by_basis"`
	Reason    string         `json:"reason"`
}

type reconcileDoc struct {
	Schema       string         `json:"schema"`
	GeneratedAt  time.Time      `json:"generated_at"`
	WindowS      int64          `json:"window_s"`
	Tolerance    float64        `json:"tolerance"`
	PriceVersion string         `json:"price_version"`
	PriceSource  string         `json:"price_source"`
	Gate         reconcileGate  `json:"gate"`
	Rows         []reconcileRow `json:"rows"`
	RowsOmitted  int            `json:"rows_omitted"`
	Note         string         `json:"note"`
}

func (s *Server) handleSpendReconcile(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r, "window", "provider", "all"); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	rd, ok := s.Store.(SpendCheckReader)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "this store keeps no spend checks")
		return
	}
	q := r.URL.Query()
	window := reconcileDefaultWindow
	if v := q.Get("window"); v != "" {
		d, err := parseWindow(v)
		if err != nil || d <= 0 || d > reconcileMaxWindow {
			writeErr(w, http.StatusBadRequest, "window must be a duration such as 24h or 7d, at most 90d")
			return
		}
		window = d
	}
	provider := q.Get("provider")
	switch provider {
	case "", "claude", "codex-1", "codex-2":
	default:
		writeErr(w, http.StatusBadRequest, "provider must be claude, codex-1 or codex-2")
		return
	}
	allRows := false
	switch q.Get("all") {
	case "", "0", "false":
	case "1", "true":
		allRows = true
	default:
		writeErr(w, http.StatusBadRequest, "all must be true or false")
		return
	}
	now := s.now().UTC()
	rows, err := rd.SpendChecks(r.Context(), now.Add(-window))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	doc := reconcileDoc{
		Schema: SchemaSpendReconcile, GeneratedAt: now, WindowS: int64(window / time.Second),
		Tolerance: accounting.ReconcileTolerance, PriceVersion: accounting.PriceVersion,
		PriceSource: accounting.PriceSource, Note: reconcileNote, Rows: []reconcileRow{},
		Gate: reconcileGate{Unchecked: map[string]int{}},
	}
	var out []reconcileRow
	for _, row := range rows {
		if provider != "" && row.Provider != provider {
			continue
		}
		basis := "not-recorded"
		if row.CheckBasis != nil {
			basis = *row.CheckBasis
		}
		verdict, delta := accounting.Compare(row.ReportedUSD, accounting.SpendCheck{USD: row.CheckUSD, Basis: basis})
		if delta != nil {
			pct := *delta * 100
			delta = &pct
		}
		doc.Gate.Readings++
		switch verdict {
		case accounting.VerdictUnchecked:
			doc.Gate.Unchecked[basis]++
		case accounting.VerdictWithin:
			doc.Gate.Checked++
			doc.Gate.Within++
		default:
			doc.Gate.Checked++
			doc.Gate.Outside++
		}
		out = append(out, reconcileRow{
			PlacementID: row.PlacementID, Provider: row.Provider, AccountSlot: row.AccountSlot,
			ObservedAt: row.ObservedAt, ReportedUSD: row.ReportedUSD, CheckUSD: row.CheckUSD, DeltaPct: delta,
			Basis: basis, PriceVersion: row.PriceVersion, Verdict: verdict,
		})
	}
	switch {
	case doc.Gate.Outside > 0:
		doc.Gate.Verdict, doc.Gate.Reason = GateFail, "a checked reading differs from its recomputation by more than the tolerance"
	case doc.Gate.Checked == 0:
		doc.Gate.Verdict, doc.Gate.Reason = GateUnknown, "no final reading in the window could be checked"
	default:
		doc.Gate.Verdict, doc.Gate.Reason = GatePass, "every checked reading is within the tolerance"
	}
	// Outside rows first, then newest; only rows that matter unless all=true.
	rank := func(v string) int {
		switch v {
		case accounting.VerdictOutside, accounting.VerdictBelow:
			return 0
		case accounting.VerdictWithin:
			return 1
		}
		return 2
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := rank(out[i].Verdict), rank(out[j].Verdict); a != b {
			return a < b
		}
		return out[i].ObservedAt.After(out[j].ObservedAt)
	})
	for _, row := range out {
		if !allRows && row.Verdict == accounting.VerdictUnchecked {
			doc.RowsOmitted++
			continue
		}
		if len(doc.Rows) >= reconcileMaxRows {
			doc.RowsOmitted++
			continue
		}
		doc.Rows = append(doc.Rows, row)
	}
	writeJSON(w, http.StatusOK, doc)
}
