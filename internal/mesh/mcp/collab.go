package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/collab"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func (m *Mesh) collabService() *collab.Service {
	svc := collab.NewService()
	if m.Now != nil {
		svc.Now = m.Now
	}
	svc.Send = func(ctx context.Context, target, body string) (string, bool, error) {
		out, err := m.SendMessage(ctx, target, body, "")
		if err != nil {
			return "", false, err
		}
		var msgID string
		delivered := false
		switch r := out["result"].(type) {
		case relay.Result:
			msgID = r.MsgID
			delivered = r.Verdict == "QUEUED" || r.Verdict == "ACCEPTED" || r.Verdict == "DELIVERED"
		case *relay.Result:
			if r != nil {
				msgID = r.MsgID
				delivered = r.Verdict == "QUEUED" || r.Verdict == "ACCEPTED" || r.Verdict == "DELIVERED"
			}
		case map[string]any:
			if id, ok := r["msg_id"].(string); ok && id != "" {
				msgID = id
			} else if id, ok := r["message_id"].(string); ok {
				msgID = id
			}
			if verdict, ok := r["verdict"].(string); ok && (verdict == "QUEUED" || verdict == "ACCEPTED" || verdict == "DELIVERED") {
				delivered = true
			}
		}
		return msgID, delivered, nil
	}
	return svc
}

func (m *Mesh) discoverCandidates(ctx context.Context, host string) ([]collab.AgentCandidate, error) {
	raw, err := m.ListAgents(ctx, host)
	if err != nil {
		return nil, err
	}
	var out []collab.AgentCandidate
	if agents, ok := raw["agents"].([]Agent); ok {
		for _, a := range agents {
			out = append(out, collab.AgentCandidate{
				Host:           a.Host,
				SessionID:      a.SessionID,
				Name:           a.Name,
				Tool:           a.Tool,
				Status:         a.Status,
				ProcessID:      a.ProcessID,
				Inbound:        a.Inbound,
				MailboxEnabled: a.MailboxEnabled,
				ThreadID:       a.ThreadID,
				Cwd:            a.Cwd,
				Address:        a.Address,
			})
		}
	}
	return out, nil
}

func (m *Mesh) CollabMatchPeers(ctx context.Context, host string, scopes []string, includeOvernight bool) (collab.MatchPeersResult, error) {
	candidates, err := m.discoverCandidates(ctx, host)
	if err != nil {
		return collab.MatchPeersResult{}, err
	}
	return m.collabService().MatchPeers(candidates, scopes, includeOvernight), nil
}

func (m *Mesh) CollabProposeLanes(ctx context.Context, lanes []collab.LaneSpec, includeOvernight bool) (collab.ProposeLanesResult, error) {
	return m.collabService().ProposeLanes(ctx, lanes, includeOvernight)
}

func (m *Mesh) CollabSelfOrganize(ctx context.Context, scopes, hosts []string, lanes []collab.LaneSpec, includeOvernight, apply, requireReadiness bool) (collab.SelfOrganizeResult, error) {
	candidates, err := m.discoverCandidates(ctx, "")
	if err != nil {
		return collab.SelfOrganizeResult{}, err
	}
	svc := m.collabService()
	svc.RequireKnownWorkloadReadiness = requireReadiness
	return svc.SelfOrganize(ctx, candidates, lanes, scopes, hosts, includeOvernight, apply)
}

func (m *Mesh) CollabVerifyReceipts(msgIDs []string) (collab.VerifyReceiptsResult, error) {
	return m.collabService().VerifyReceipts(msgIDs)
}

func (m *Mesh) collabTools() []Tool {
	return []Tool{
		{
			Name:        "fleet_collab_match_peers",
			Description: "Discover active Claude/Codex/AGY/Cline sessions deduplicated by (host,pid), score scope affinity across scope-a/scope-b/secrets/ralph/cloud/psi/tui/mcp, refuse banned CIDs, and gate associate hosts on 00:00-08:00 America/Los_Angeles.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"host":{"type":"string"},"scopes":{"type":"array","items":{"type":"string"}},"include_overnight":{"type":"boolean"}},"additionalProperties":false}`),
			Annotations: &Annotations{ReadOnlyHint: true, IdempotentHint: true},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					Host             string   `json:"host"`
					Scopes           []string `json:"scopes"`
					IncludeOvernight bool     `json:"include_overnight"`
				}
				if err := decodeMailboxArgs(raw, &a); err != nil {
					return nil, err
				}
				return m.CollabMatchPeers(ctx, strings.TrimSpace(a.Host), a.Scopes, a.IncludeOvernight)
			},
		},
		{
			Name:        "fleet_collab_propose_lanes",
			Description: "Validate supplemental collaboration lanes fail-closed against hg-tier1 conflict-check, host policy, and banned CIDs, returning [NO-ACK-LOOP] secret-scrubbed payloads.",
			InputSchema: json.RawMessage(`{"type":"object","required":["lanes"],"properties":{"lanes":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"repo":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}},"scope_category":{"type":"string"},"target_host":{"type":"string"},"target_session":{"type":"string"},"test_cmd":{"type":"string"},"summary":{"type":"string"}},"required":["repo","paths"],"additionalProperties":false}},"include_overnight":{"type":"boolean"}},"additionalProperties":false}`),
			Annotations: &Annotations{ReadOnlyHint: true, IdempotentHint: true},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					Lanes            []collab.LaneSpec `json:"lanes"`
					IncludeOvernight bool              `json:"include_overnight"`
				}
				if err := decodeMailboxArgs(raw, &a); err != nil {
					return nil, err
				}
				return m.CollabProposeLanes(ctx, a.Lanes, a.IncludeOvernight)
			},
		},
		{
			Name:        "fleet_collab_self_organize",
			Description: "Rank 10-node fleet PSI and Spot capacity, recruit deduplicated top-level peers, optionally dispatch [NO-ACK-LOOP] messages via fleet-mesh and agy-http-wake, and record 4-stage delivery receipts.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"scopes":{"type":"array","items":{"type":"string"}},"hosts":{"type":"array","items":{"type":"string"}},"lanes":{"type":"array","items":{"type":"object"}},"include_overnight":{"type":"boolean"},"apply":{"type":"boolean"},"require_known_workload_readiness":{"type":"boolean","description":"Defer recruitment without provider readiness evidence. Current receivers report unknown."}},"additionalProperties":false}`),
			Annotations: &Annotations{ReadOnlyHint: false, IdempotentHint: false},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					Scopes           []string          `json:"scopes"`
					Hosts            []string          `json:"hosts"`
					Lanes            []collab.LaneSpec `json:"lanes"`
					IncludeOvernight bool              `json:"include_overnight"`
					Apply            bool              `json:"apply"`
					RequireReadiness bool              `json:"require_known_workload_readiness"`
				}
				if err := decodeMailboxArgs(raw, &a); err != nil {
					return nil, err
				}
				return m.CollabSelfOrganize(ctx, a.Scopes, a.Hosts, a.Lanes, a.IncludeOvernight, a.Apply, a.RequireReadiness)
			},
		},
		{
			Name:        "fleet_collab_verify_receipts",
			Description: "Inspect the local self-organize receipt ledger. Untracked IDs return unknown, including direct fleet_send_message IDs without ledger entries. For a native Claude queue receipt use hg-cc-msg-status with its message ID, target session and host.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"msg_ids":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`),
			Annotations: &Annotations{ReadOnlyHint: true, IdempotentHint: true},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					MsgIDs []string `json:"msg_ids"`
				}
				if err := decodeMailboxArgs(raw, &a); err != nil {
					return nil, err
				}
				return m.CollabVerifyReceipts(a.MsgIDs)
			},
		},
	}
}
