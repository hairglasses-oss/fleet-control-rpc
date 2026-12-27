package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// providerView is one host's judged state for one provider. state is
// walled, ok or unknown; reason says why in a short fixed shape; since and
// until are set only for walled (until null = the end is not known). It names
// no slot or path; a reason derived from an account names only its opaque
// label, never an address.
type providerView struct {
	State  string     `json:"state"`
	Reason string     `json:"reason"`
	Since  *time.Time `json:"since"`
	Until  *time.Time `json:"until"`
}

// providersView is keyed by provider name; both names are always present.
type providersView map[string]providerView

func judgedView(j model.ProviderJudgment) providerView {
	return providerView{State: j.State, Reason: j.Reason, Since: j.Since, Until: j.Until}
}

// providersFor renders one host's record (nil = never reported): the same
// pure judgment for every reader.
//
// accts is the per-provider, per-account judgment (model.JudgeAccounts) the
// overlay reads; nil or empty leaves every per-host judgment as it was.
func providersFor(rec *model.ProvidersRecord, now time.Time, accts map[string]map[string]model.AccountState) providersView {
	out := providersView{}
	for _, name := range model.ProviderNames {
		var pr *model.ProviderRecord
		if rec != nil {
			if p, ok := rec.Providers[name]; ok {
				pr = &p
			}
		}
		out[name] = judgedView(model.OverlayAccounts(model.JudgeProvider(pr, now), pr, accts[name]))
	}
	return out
}

// loadProviders reads every stored provider record once and judges one view
// per host in snaps. A store without provider support, or a host that never
// reported, reads unknown. It only reads.
func (s *Server) loadProviders(ctx context.Context, snaps []model.HostSnapshot, now time.Time) (map[string]providersView, error) {
	var recs map[string]model.ProvidersRecord
	if ps, ok := s.Store.(model.ProviderStore); ok {
		var err error
		if recs, err = ps.AllProviders(ctx); err != nil {
			return nil, err
		}
	}
	accts := model.JudgeAccounts(recs, now)
	out := make(map[string]providersView, len(snaps))
	for _, sn := range snaps {
		var rec *model.ProvidersRecord
		if r, ok := recs[sn.Host.Hid]; ok {
			rec = &r
		}
		out[sn.Host.Hid] = providersFor(rec, now, accts)
	}
	return out, nil
}

// handlePutProviders is a host's own report of which provider slots can run
// work. The body is validated whole, never partly applied; the store keeps
// what it must (handoffs) across reports. 204 on success.
func (s *Server) handlePutProviders(w http.ResponseWriter, r *http.Request) {
	rawHid := r.PathValue("hid")
	hid := s.canonicalHostHid(r.Context(), rawHid)
	if !s.authHost(w, r, hid) {
		return
	}
	ps, ok := s.Store.(model.ProviderStore)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "provider state is not supported by this store")
		return
	}
	var body model.ProvidersBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "body too large")
			return
		}
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if dec.More() {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if body.Host == rawHid {
		body.Host = hid
	}
	now := s.now()
	if err := body.Validate(hid, now); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := ps.PutProviders(r.Context(), hid, body, now); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
