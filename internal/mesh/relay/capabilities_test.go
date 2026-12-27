package relay_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/mcp"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func TestReplyRouteCapabilities(t *testing.T) {
	data, err := json.Marshal(relay.Capabilities())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Schema string
		Route  struct {
			Tool       string            `json:"mcp_tool"`
			Flag       string            `json:"cli_flag"`
			Modes      map[string]string `json:"sender_modes"`
			Preflight  map[string]string `json:"sender_preflight"`
			Dispatch   map[string]string `json:"receiver_dispatch"`
			Scope      string            `json:"evidence_scope"`
			Registered *bool             `json:"registration_observed"`
			Reply      *bool             `json:"reply_observed"`
			Fallback   *bool             `json:"fallback_to_ordinary_send"`
			Consent    bool              `json:"requires_current_native_binding_and_consent"`
		} `json:"reply_route"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	route := doc.Route
	if doc.Schema != "fleet.capabilities.v1" || route.Tool != "fleet_send_request" || route.Flag != "--require-reply" {
		t.Fatal("missing strict request contract", route)
	}
	var tools []string
	for _, tool := range (&mcp.Mesh{}).Tools() {
		tools = append(tools, tool.Name)
	}
	if !slices.Contains(tools, route.Tool) {
		t.Fatalf("advertised MCP tool %s is absent", route.Tool)
	}
	if route.Preflight["method"] != "GET" || route.Preflight["path"] != "/v1/mailbox/{session}/ready" || route.Dispatch["method"] != "POST" || route.Dispatch["path"] != "/v1/inbox/{target}/require-reply" {
		t.Fatal("strict route changed", route)
	}
	if len(route.Modes) != 4 || route.Modes["claude"] != "native_owner_process" || route.Modes["codex"] != "standalone_native_owner_process" || route.Modes["agy"] != "unsupported" || route.Modes["cline"] != "unsupported" {
		t.Fatal("invalid originator modes", route.Modes)
	}
	if route.Scope != "static_build_contract" || !route.Consent || route.Fallback == nil || *route.Fallback || route.Registered == nil || *route.Registered || route.Reply == nil || *route.Reply {
		t.Fatal("ambiguous runtime evidence", route)
	}
}
