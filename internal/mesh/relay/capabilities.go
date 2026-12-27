package relay

const strictPauseReason = "strict_intake_paused"

// Capabilities names independently qualified transports. Durable acceptance
// never implies native wake, model observation or task completion.
func Capabilities() map[string]any {
	providers := map[string]any{}
	for _, p := range []string{"claude", "codex", "agy", "cline"} {
		push := "unsupported"
		if p == "claude" {
			push = "native_uds_when_receiver_allows"
		}
		providers[p] = map[string]any{"discovery": "native_owner_binding_required_for_logical_identity", "durable_mailbox": "requires_configured_store_and_native_owner_consent", "read_ack_reply": "tool_boundary_pull", "native_push": push, "active_turn_steering": "requires_existing_native_owner_endpoint; not_qualified_by_mesh", "terminal_injection": false, "acceptance_proves": "durable_intent_only", "reply_proves": "correlated_response_only"}
	}
	replyRoute := map[string]any{
		"intake_paused": strictIntakePaused,
		"mcp_tool":      "fleet_send_request",
		"cli_flag":      "--require-reply",
		"sender_modes": map[string]string{
			"claude": "native_owner_process",
			"codex":  "standalone_native_owner_process",
			"agy":    "unsupported",
			"cline":  "unsupported",
		},
		"shared_codex_refusal":                        "shared_thread_identity_unavailable",
		"sender_preflight":                            map[string]string{"method": "GET", "path": "/v1/mailbox/{session}/ready"},
		"receiver_dispatch":                           map[string]string{"method": "POST", "path": "/v1/inbox/{target}/require-reply"},
		"target_address":                              "<host>/<exact-session-uuid>",
		"requires_current_native_binding_and_consent": true,
		"fallback_to_ordinary_send":                   false,
		"evidence_scope":                              "static_build_contract",
		"registration_observed":                       false,
		"reply_observed":                              false,
	}
	return map[string]any{"schema": "fleet.capabilities.v1", "reply_route": replyRoute, "providers": providers, "owners": map[string]string{"provider_handoff": "hg-provider-handoff", "handoff_monitor": "hg-fleet-handoff-monitor", "codex_queue": "codex_native_queue.py"}, "privacy": "history exports require separate model-safe qualification", "auth_scope": "authenticated_host; native-bound session clients"}
}
