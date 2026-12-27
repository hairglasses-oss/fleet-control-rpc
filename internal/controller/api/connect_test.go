package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	fleetv1 "github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1"
	"github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1/fleetv1connect"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const addrLoop = "127.0.0.1:41000"

var loopNode2 = Node{Name: "studio-host-2", Tags: []string{"tag:agent-host"}, IP: "127.0.0.1"}

func fleetClient(t *testing.T, r *rig, node Node, opts ...connect.ClientOption) fleetv1connect.FleetServiceClient {
	t.Helper()
	r.srv.Whois = StaticWhois{"127.0.0.1": node}
	r.h = r.srv.Handler()
	ts := httptest.NewUnstartedServer(r.h)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return fleetv1connect.NewFleetServiceClient(ts.Client(), ts.URL, opts...)
}

func TestEveryRPCHasAnHTTPTwin(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	mux := r.srv.routes()
	methods := fleetv1.File_fleet_v1_fleet_proto.Services().ByName("FleetService").Methods()
	if methods.Len() == 0 {
		t.Fatal("FleetService has no methods")
	}
	if methods.Len() != len(rpcTwins) {
		t.Errorf("FleetService has %d RPCs, rpcTwins has %d", methods.Len(), len(rpcTwins))
	}
	for i := 0; i < methods.Len(); i++ {
		name := string(methods.Get(i).Name())
		tw, ok := rpcTwins[name]
		if !ok {
			t.Errorf("%s: no HTTP twin", name)
			continue
		}
		path := strings.NewReplacer("{hid}", "node-2", "{id}", "x").Replace(tw.Path)
		req := httptest.NewRequest(tw.Method, path, nil)
		_, pattern := mux.Handler(req)
		if pattern != tw.Method+" "+tw.Path {
			t.Errorf("%s: twin %s %s resolves to pattern %q", name, tw.Method, tw.Path, pattern)
		}
		rpcReq := httptest.NewRequest(http.MethodPost, "/"+fleetv1connect.FleetServiceName+"/"+name, nil)
		if _, rpcPattern := mux.Handler(rpcReq); rpcPattern != "/"+fleetv1connect.FleetServiceName+"/" {
			t.Errorf("%s: RPC path resolves to pattern %q", name, rpcPattern)
		}
	}
}

func TestFleetServiceListHostsMatchesHTTP(t *testing.T) {
	protocols := map[string][]connect.ClientOption{
		"connect": nil,
		"grpc":    {connect.WithGRPC()},
		"grpcweb": {connect.WithGRPCWeb()},
	}
	for name, opts := range protocols {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.store.snaps = []model.HostSnapshot{
				{Host: model.Host{Hid: "node-1", RegistryName: "studio-host", Tag: model.TagAgentHost, State: model.HostActive}},
				{Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", Tag: model.TagAgentHost, State: model.HostActive}},
			}
			c := fleetClient(t, r, loopNode2, opts...)
			res, err := c.ListHosts(context.Background(), connect.NewRequest(&fleetv1.ListHostsRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			want := decode(t, r.do("GET", "/v1/hosts", addrLoop, nil))
			rows := want["hosts"].([]any)
			if len(rows) == 0 || len(res.Msg.GetHosts()) != len(rows) {
				t.Fatalf("rpc hosts %d, http hosts %d", len(res.Msg.GetHosts()), len(rows))
			}
			if res.Msg.GetSchema() != want["schema"] {
				t.Errorf("schema %q, want %v", res.Msg.GetSchema(), want["schema"])
			}
			for i, row := range rows {
				h := row.(map[string]any)
				got := res.Msg.GetHosts()[i]
				if got.GetHid() != h["hid"] || got.GetState() != h["state"] || got.GetLiveness() != h["liveness"] {
					t.Errorf("row %d: rpc %s/%s/%s, http %v/%v/%v", i, got.GetHid(), got.GetState(), got.GetLiveness(), h["hid"], h["state"], h["liveness"])
				}
				if got.GetExcluded() != h["excluded"] {
					t.Errorf("row %d: excluded %v, want %v", i, got.GetExcluded(), h["excluded"])
				}
				raw, err := json.Marshal(got.GetDetail().AsMap())
				if err != nil {
					t.Fatal(err)
				}
				wantRaw, _ := json.Marshal(h)
				if string(raw) != string(wantRaw) {
					t.Errorf("row %d detail differs from the HTTP row", i)
				}
			}
		})
	}
}

func TestFleetServiceHealthz(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	c := fleetClient(t, r, loopNode2)
	res, err := c.Healthz(context.Background(), connect.NewRequest(&fleetv1.HealthzRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Msg.GetOk() || res.Msg.GetDetail().AsMap()["now"] != "2026-11-08T01:30:00Z" {
		t.Errorf("healthz %v", res.Msg)
	}
}

func TestFleetServiceErrorsFollowTheTwin(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	c := fleetClient(t, r, loopNode2)
	ctx := context.Background()

	w := r.do("GET", "/v1/placements/nope", addrLoop, nil)
	if w.Code < 400 {
		t.Fatalf("precondition: GET /v1/placements/nope is %d", w.Code)
	}
	_, err := c.GetPlacement(ctx, connect.NewRequest(&fleetv1.GetPlacementRequest{PlacementId: "nope"}))
	if connect.CodeOf(err) != codeFor(w.Code) {
		t.Errorf("GetPlacement: code %v, twin status %d wants %v", connect.CodeOf(err), w.Code, codeFor(w.Code))
	}
	if err == nil || !strings.Contains(err.Error(), decode(t, w)["error"].(string)) {
		t.Errorf("GetPlacement: error %v does not carry the twin message", err)
	}

	_, err = c.GetPlacement(ctx, connect.NewRequest(&fleetv1.GetPlacementRequest{}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("GetPlacement without an id: %v", err)
	}

	w = r.do("GET", "/v1/placements?state=bogus", addrLoop, nil)
	_, err = c.ListPlacements(ctx, connect.NewRequest(&fleetv1.ListPlacementsRequest{States: []string{"bogus"}}))
	if w.Code != http.StatusBadRequest || connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("ListPlacements bogus state: http %d, rpc %v", w.Code, err)
	}

	bad, _ := structpb.NewStruct(map[string]any{"schema": "nope", "hid": "node-2"})
	w = r.do("POST", "/v1/hosts/node-2/heartbeat", addrLoop, `{"schema":"nope","hid":"node-2"}`)
	_, err = c.Heartbeat(ctx, connect.NewRequest(&fleetv1.HeartbeatRequest{Hid: "node-2", Report: bad}))
	if w.Code < 400 || connect.CodeOf(err) != codeFor(w.Code) {
		t.Errorf("Heartbeat bad schema: http %d, rpc %v", w.Code, err)
	}
	_, err = c.Heartbeat(ctx, connect.NewRequest(&fleetv1.HeartbeatRequest{Hid: "node-2"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Heartbeat without a report: %v", err)
	}

	empty, _ := structpb.NewStruct(map[string]any{})
	w = r.do("POST", "/v1/run", addrLoop, `{}`)
	_, err = c.Run(ctx, connect.NewRequest(&fleetv1.RunRequest{Spec: empty}))
	if w.Code < 400 || connect.CodeOf(err) != codeFor(w.Code) {
		t.Errorf("Run empty spec: http %d, rpc %v", w.Code, err)
	}
	if len(r.store.calls()) != 0 {
		t.Errorf("refused calls reached the store: %v", r.store.calls())
	}
}

func TestFleetServiceHeartbeatMatchesHTTP(t *testing.T) {
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}
	raw, err := json.Marshal(hb)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	report, err := structpb.NewStruct(doc)
	if err != nil {
		t.Fatal(err)
	}
	httpRig := newRig(t, &fakeLauncher{})
	httpRig.srv.Whois = StaticWhois{"127.0.0.1": loopNode2}
	httpRig.h = httpRig.srv.Handler()
	w := httpRig.do("POST", "/v1/hosts/node-2/heartbeat", addrLoop, raw)

	r := newRig(t, &fakeLauncher{})
	c := fleetClient(t, r, loopNode2)
	res, err := c.Heartbeat(context.Background(), connect.NewRequest(&fleetv1.HeartbeatRequest{Hid: "node-2", Report: report}))
	if w.Code >= 400 {
		if connect.CodeOf(err) != codeFor(w.Code) {
			t.Fatalf("http %d, rpc %v", w.Code, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("http %d, rpc %v", w.Code, err)
	}
	got, _ := json.Marshal(res.Msg.GetDetail().AsMap())
	want, _ := json.Marshal(decode(t, w))
	if string(got) != string(want) {
		t.Errorf("heartbeat reply %s, http %s", got, want)
	}
	if len(r.store.calls()) != len(httpRig.store.calls()) {
		t.Errorf("store calls: rpc %v, http %v", r.store.calls(), httpRig.store.calls())
	}
}

func TestFleetServiceKeepsTheMiddleware(t *testing.T) {
	ctx := context.Background()

	r := newRig(t, &fakeLauncher{})
	c := fleetClient(t, r, Node{Name: "stranger", IP: "127.0.0.1"})
	_, err := c.ListHosts(ctx, connect.NewRequest(&fleetv1.ListHostsRequest{}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("untagged node: %v", err)
	}
	_, err = c.Healthz(ctx, connect.NewRequest(&fleetv1.HealthzRequest{}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("untagged node on Healthz: %v", err)
	}

	r = newRig(t, &fakeLauncher{})
	c = fleetClient(t, r, Node{Name: "  ", IP: "127.0.0.1"})
	_, err = c.ListHosts(ctx, connect.NewRequest(&fleetv1.ListHostsRequest{}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("unknown node: %v", err)
	}

	r = newRig(t, &fakeLauncher{})
	r.srv.Flag = func() bool { return false }
	c = fleetClient(t, r, loopNode2)
	_, err = c.ListHosts(ctx, connect.NewRequest(&fleetv1.ListHostsRequest{}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("flag off: %v", err)
	}

	r = newRig(t, &fakeLauncher{})
	c = fleetClient(t, r, loopNode2)
	other, _ := structpb.NewStruct(map[string]any{"schema": agent.SchemaHeartbeat, "hid": "node-1"})
	_, err = c.Heartbeat(ctx, connect.NewRequest(&fleetv1.HeartbeatRequest{Hid: "node-1", Report: other}))
	w := r.do("POST", "/v1/hosts/node-1/heartbeat", addrLoop, `{"schema":"`+agent.SchemaHeartbeat+`","hid":"node-1"}`)
	if w.Code < 400 || connect.CodeOf(err) != codeFor(w.Code) {
		t.Errorf("heartbeat for another host: http %d, rpc %v", w.Code, err)
	}
}

func TestFleetServiceH2CAndEveryRPCTwin(t *testing.T) {
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	r.srv.Whois = StaticWhois{"127.0.0.1": loopNode2}
	r.store.hosts["node-2"] = model.Host{Hid: "node-2", RegistryName: "studio-host-2", Tag: model.TagAgentHost, State: model.HostActive}
	r.store.snaps = []model.HostSnapshot{
		{Host: r.store.hosts["node-2"]},
	}
	r.h = r.srv.Handler()

	ts := httptest.NewUnstartedServer(r.h)
	ts.Config.Protocols = H2CProtocols()
	ts.Start()
	t.Cleanup(ts.Close)

	// 1. Plain gRPC over cleartext HTTP/2 (h2c prior knowledge).
	h2cProto := new(http.Protocols)
	h2cProto.SetUnencryptedHTTP2(true)
	grpcHTTP := &http.Client{Transport: &http.Transport{Protocols: h2cProto}}
	t.Cleanup(grpcHTTP.CloseIdleConnections)
	gc := fleetv1connect.NewFleetServiceClient(grpcHTTP, ts.URL, connect.WithGRPC())

	ctx := context.Background()
	hz, err := gc.Healthz(ctx, connect.NewRequest(&fleetv1.HealthzRequest{}))
	if err != nil || !hz.Msg.GetOk() {
		t.Fatalf("h2c gRPC Healthz: res=%v err=%v", hz, err)
	}
	lh, err := gc.ListHosts(ctx, connect.NewRequest(&fleetv1.ListHostsRequest{}))
	if err != nil || len(lh.Msg.GetHosts()) != 1 {
		t.Fatalf("h2c gRPC ListHosts: res=%v err=%v", lh, err)
	}

	hbRaw, _ := json.Marshal(agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0})
	var hbMap map[string]any
	_ = json.Unmarshal(hbRaw, &hbMap)
	hbReport, _ := structpb.NewStruct(hbMap)
	if _, err := gc.Heartbeat(ctx, connect.NewRequest(&fleetv1.HeartbeatRequest{Hid: "node-2", Report: hbReport})); err != nil {
		t.Fatalf("h2c gRPC Heartbeat: %v", err)
	}

	runSpec, _ := structpb.NewStruct(map[string]any{
		"schema":  "fleet.run.v1",
		"kind":    "job",
		"classes": map[string]any{"cpu": "std+"},
		"cmd":     []any{"true"},
		"holder":  "h2c-test",
	})
	runRes, err := gc.Run(ctx, connect.NewRequest(&fleetv1.RunRequest{Spec: runSpec}))
	if err != nil || runRes.Msg.GetPlacement().GetPlacementId() == "" {
		t.Fatalf("h2c gRPC Run: res=%v err=%v", runRes, err)
	}
	pid := runRes.Msg.GetPlacement().GetPlacementId()

	gp, err := gc.GetPlacement(ctx, connect.NewRequest(&fleetv1.GetPlacementRequest{PlacementId: pid}))
	if err != nil || gp.Msg.GetPlacement().GetPlacementId() != pid {
		t.Fatalf("h2c gRPC GetPlacement: res=%v err=%v", gp, err)
	}
	lp, err := gc.ListPlacements(ctx, connect.NewRequest(&fleetv1.ListPlacementsRequest{}))
	if err != nil || len(lp.Msg.GetPlacements()) != 1 {
		t.Fatalf("h2c gRPC ListPlacements: res=%v err=%v", lp, err)
	}

	// 2. Connect over HTTP/1.1 on the exact same listener.
	cc := fleetv1connect.NewFleetServiceClient(ts.Client(), ts.URL)
	if res, err := cc.Healthz(ctx, connect.NewRequest(&fleetv1.HealthzRequest{})); err != nil || !res.Msg.GetOk() {
		t.Fatalf("Connect Healthz on h2c listener: res=%v err=%v", res, err)
	}

	// 3. Plain HTTP/1.1 /v1 route on the exact same listener.
	resp, err := ts.Client().Get(ts.URL + "/v1/hosts")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP/1.1 GET /v1/hosts status=%d, want 200", resp.StatusCode)
	}
}
