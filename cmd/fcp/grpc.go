package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	fleetv1 "github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1"
	"github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1/fleetv1connect"
)

var grpcVerbs = map[string]bool{
	"healthz":    true,
	"hosts":      true,
	"placements": true,
	"placement":  true,
	"run":        true,
}

func (c *cli) grpcClient() (fleetv1connect.FleetServiceClient, string, func(http.Header), *exitErr) {
	base, ue := c.baseURL()
	if ue != nil {
		return nil, "", nil, ue
	}
	id, secret, hasCF, ue := c.cfAccessCreds(base)
	if ue != nil {
		return nil, "", nil, ue
	}
	u, _ := url.Parse(base)
	hc := c.hc
	if u != nil && u.Scheme == "http" {
		p := new(http.Protocols)
		p.SetUnencryptedHTTP2(true)
		var baseTr *http.Transport
		if t, ok := c.hc.Transport.(*http.Transport); ok && t != nil {
			baseTr = t.Clone()
		} else if c.hc.Transport == nil {
			if dt, ok := http.DefaultTransport.(*http.Transport); ok {
				baseTr = dt.Clone()
			} else {
				baseTr = &http.Transport{}
			}
		}
		if baseTr != nil {
			baseTr.Protocols = p
			hc = &http.Client{
				Transport:     baseTr,
				CheckRedirect: c.hc.CheckRedirect,
				Jar:           c.hc.Jar,
				Timeout:       c.hc.Timeout,
			}
		}
	}
	client := fleetv1connect.NewFleetServiceClient(hc, base, connect.WithGRPC())
	apply := func(h http.Header) {
		if hasCF {
			h.Set(cfAccessClientIDHeader, id)
			h.Set(cfAccessClientSecretHeader, secret)
		}
	}
	return client, base, apply, nil
}

func mapGRPCError(rpc string, err error) error {
	var urlErr *url.Error
	var opErr *net.OpError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &urlErr) || errors.As(err, &opErr) {
		return &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: gRPC %s: %v", rpc, err)}
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		if errors.As(ce.Unwrap(), &urlErr) || errors.As(ce.Unwrap(), &opErr) {
			return &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: gRPC %s: %v", rpc, err)}
		}
		return &exitErr{code: exitHTTP, msg: fmt.Sprintf("fcp: gRPC %s: controller returned %s: %s", rpc, ce.Code(), clean(ce.Message()))}
	}
	return &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: gRPC %s: %v", rpc, err)}
}

func encodeJSONReply(status int, v any) (*reply, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: marshal gRPC reply: %v", err)}
	}
	return &reply{status: status, body: raw}, nil
}

func (c *cli) grpcHealthz() (*reply, error) {
	client, _, apply, ue := c.grpcClient()
	if ue != nil {
		return nil, ue
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req := connect.NewRequest(&fleetv1.HealthzRequest{})
	apply(req.Header())
	res, err := client.Healthz(ctx, req)
	if err != nil {
		return nil, mapGRPCError("Healthz", err)
	}
	doc := map[string]any{"ok": res.Msg.GetOk()}
	if d := res.Msg.GetDetail(); d != nil {
		doc = d.AsMap()
	}
	return encodeJSONReply(http.StatusOK, doc)
}

func (c *cli) grpcListHosts() (*reply, error) {
	client, _, apply, ue := c.grpcClient()
	if ue != nil {
		return nil, ue
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req := connect.NewRequest(&fleetv1.ListHostsRequest{})
	apply(req.Header())
	res, err := client.ListHosts(ctx, req)
	if err != nil {
		return nil, mapGRPCError("ListHosts", err)
	}
	hosts := make([]any, 0, len(res.Msg.GetHosts()))
	for _, h := range res.Msg.GetHosts() {
		if h.GetDetail() != nil {
			hosts = append(hosts, h.GetDetail().AsMap())
			continue
		}
		hosts = append(hosts, map[string]any{
			"hid":           h.GetHid(),
			"registry_name": h.GetRegistryName(),
			"state":         h.GetState(),
			"liveness":      h.GetLiveness(),
			"excluded":      h.GetExcluded(),
			"tags":          h.GetTags(),
			"heartbeat_at":  h.GetHeartbeatAt(),
			"agent_version": h.GetAgentVersion(),
		})
	}
	return encodeJSONReply(http.StatusOK, map[string]any{
		"schema":       res.Msg.GetSchema(),
		"generated_at": res.Msg.GetGeneratedAt(),
		"hosts":        hosts,
	})
}

func (c *cli) grpcListPlacements(stateCSV, limitStr string) (*reply, error) {
	client, _, apply, ue := c.grpcClient()
	if ue != nil {
		return nil, ue
	}
	pbReq := &fleetv1.ListPlacementsRequest{}
	if strings.TrimSpace(stateCSV) != "" {
		for _, s := range strings.Split(stateCSV, ",") {
			if s = strings.TrimSpace(s); s != "" {
				pbReq.States = append(pbReq.States, s)
			}
		}
	}
	if strings.TrimSpace(limitStr) != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(limitStr), 10, 32)
		if err != nil {
			return nil, usageErr("bad --limit %q: %v", limitStr, err)
		}
		pbReq.Limit = int32(n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req := connect.NewRequest(pbReq)
	apply(req.Header())
	res, err := client.ListPlacements(ctx, req)
	if err != nil {
		return nil, mapGRPCError("ListPlacements", err)
	}
	pls := make([]any, 0, len(res.Msg.GetPlacements()))
	for _, p := range res.Msg.GetPlacements() {
		if p.GetDetail() != nil {
			pls = append(pls, p.GetDetail().AsMap())
			continue
		}
		pls = append(pls, map[string]any{
			"placement_id": p.GetPlacementId(),
			"kind":         p.GetKind(),
			"state":        p.GetState(),
			"hid":          p.GetHid(),
			"reason":       p.GetReason(),
		})
	}
	return encodeJSONReply(http.StatusOK, map[string]any{
		"schema":     res.Msg.GetSchema(),
		"placements": pls,
	})
}

func (c *cli) grpcGetPlacement(id string) (*reply, error) {
	client, _, apply, ue := c.grpcClient()
	if ue != nil {
		return nil, ue
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req := connect.NewRequest(&fleetv1.GetPlacementRequest{PlacementId: id})
	apply(req.Header())
	res, err := client.GetPlacement(ctx, req)
	if err != nil {
		return nil, mapGRPCError("GetPlacement", err)
	}
	p := res.Msg.GetPlacement()
	if p == nil {
		return nil, &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: gRPC GetPlacement returned nil placement"}
	}
	if p.GetDetail() != nil {
		return encodeJSONReply(http.StatusOK, p.GetDetail().AsMap())
	}
	return encodeJSONReply(http.StatusOK, map[string]any{
		"placement_id": p.GetPlacementId(),
		"kind":         p.GetKind(),
		"state":        p.GetState(),
		"hid":          p.GetHid(),
		"reason":       p.GetReason(),
	})
}

func (c *cli) grpcRun(body map[string]any, dryLocal bool) (*reply, error) {
	if dryLocal {
		base, ue := c.baseURL()
		if ue != nil {
			return nil, ue
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, usageErr("cannot encode body: %v", err)
		}
		_, _ = fmt.Fprintf(c.stdout, "dry-run-local: nothing sent\ngRPC %s/fleet.v1.FleetService/Run\n", base)
		_, _ = c.stdout.Write(pretty(raw))
		return nil, nil
	}
	client, _, apply, ue := c.grpcClient()
	if ue != nil {
		return nil, ue
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, usageErr("cannot encode body: %v", err)
	}
	var pbMap map[string]any
	if err := json.Unmarshal(raw, &pbMap); err != nil {
		return nil, usageErr("cannot decode gRPC run spec: %v", err)
	}
	spec, err := structpb.NewStruct(pbMap)
	if err != nil {
		return nil, usageErr("cannot encode gRPC run spec: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req := connect.NewRequest(&fleetv1.RunRequest{Spec: spec})
	apply(req.Header())
	res, err := client.Run(ctx, req)
	if err != nil {
		return nil, mapGRPCError("Run", err)
	}
	p := res.Msg.GetPlacement()
	var doc map[string]any
	if p != nil && p.GetDetail() != nil {
		doc = p.GetDetail().AsMap()
	} else if p != nil {
		doc = map[string]any{
			"placement_id": p.GetPlacementId(),
			"kind":         p.GetKind(),
			"state":        p.GetState(),
			"hid":          p.GetHid(),
			"reason":       p.GetReason(),
		}
	} else {
		doc = map[string]any{}
	}
	status := int(res.Msg.GetHttpStatus())
	if status == 0 {
		status = http.StatusCreated
	}
	r, err := encodeJSONReply(status, doc)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		if c.json && json.Valid(r.body) {
			_, _ = c.stdout.Write(pretty(r.body))
		}
		return nil, &exitErr{code: exitHTTP, msg: fmt.Sprintf("fcp: gRPC Run: controller returned %d %s: %s",
			status, http.StatusText(status), errText(r.body))}
	}
	return r, nil
}
