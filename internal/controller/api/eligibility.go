package api

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const eligibilitySchema = "fleet.host-eligibility.v2"

var eligibilityHID = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,63}$")

func (s *Server) handleEligibility(w http.ResponseWriter, r *http.Request) {
	node, _ := NodeFrom(r.Context())
	if !node.HasTag("tag:"+model.TagAgentHost) && !node.HasTag("tag:"+model.TagSvc) {
		writeErr(w, http.StatusForbidden, "fleet placement observer identity required")
		return
	}
	hid := r.PathValue("hid")
	if !eligibilityHID.MatchString(hid) {
		writeErr(w, http.StatusBadRequest, "invalid HID")
		return
	}
	var body runBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.Schema != eligibilitySchema || body.DryRun || body.PreferHid != "" || body.MaxWaitS != 0 || body.NotBefore != nil {
		writeErr(w, http.StatusBadRequest, "expected an immediate versioned eligibility request with the target in the path")
		return
	}
	body.Schema = model.SchemaRun
	req, code, msg := validateRun(node.Name, body)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	now := s.now()
	if _, ok := s.Store.(Halter); !ok {
		writeErr(w, http.StatusServiceUnavailable, "HALT observation unavailable")
		return
	}
	if _, ok := s.Store.(Maintainer); !ok {
		writeErr(w, http.StatusServiceUnavailable, "maintenance observation unavailable")
		return
	}
	if needsToolCaps(req) {
		if _, ok := s.Store.(ToolCapsReader); !ok {
			writeErr(w, http.StatusServiceUnavailable, "tool capability observation unavailable")
			return
		}
	}
	if msg := s.haltRefusal(r.Context(), now); msg != "" {
		writeErr(w, http.StatusServiceUnavailable, msg)
		return
	}
	if req.LockRepo != "" {
		if _, ok := s.Store.(RepoLocker); !ok {
			writeErr(w, http.StatusServiceUnavailable, "repo lock observation unavailable")
			return
		}
	}
	if len(req.Scope) > 0 {
		if _, ok := s.Store.(ScopeClaimer); !ok {
			writeErr(w, http.StatusServiceUnavailable, "scope observation unavailable")
			return
		}
	}
	d, _, err := s.placementDecision(r.Context(), &req, node.Name, now, hid, nil)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": eligibilitySchema, "hid": hid, "observed_at": now, "eligible": d.Chosen == hid, "reason": d.Reason, "candidates": d.Candidates, "execution_authorized": false, "provider_admission": "unverified"})
}
