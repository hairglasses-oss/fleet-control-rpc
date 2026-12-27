package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	fleetv1 "github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1"
	"github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1/fleetv1connect"
)

type rpcTwin struct {
	Method string
	Path   string
}

var rpcTwins = map[string]rpcTwin{
	"Healthz":        {http.MethodGet, "/v1/healthz"},
	"ListHosts":      {http.MethodGet, "/v1/hosts"},
	"Heartbeat":      {http.MethodPost, "/v1/hosts/{hid}/heartbeat"},
	"ListPlacements": {http.MethodGet, "/v1/placements"},
	"GetPlacement":   {http.MethodGet, "/v1/placements/{id}"},
	"Run":            {http.MethodPost, "/v1/run"},
}

type twinWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *twinWriter) Header() http.Header { return w.header }

func (w *twinWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *twinWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(b)
}

type fleetService struct {
	mux http.Handler
}

func (s *Server) registerFleetService(mux *http.ServeMux) {
	path, h := fleetv1connect.NewFleetServiceHandler(&fleetService{mux: mux}, connect.WithReadMaxBytes(maxBody))
	mux.Handle(path, h)
}

// H2CProtocols returns http.Protocols enabling both HTTP/1.1 and cleartext
// HTTP/2 (h2c) on the same listener for plain gRPC, Connect, and /v1 clients.
func H2CProtocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return p
}

// NewHTTPServer builds the controller HTTP server with HTTP/1.1 + h2c enabled.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         H2CProtocols(),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

func codeFor(status int) connect.Code {
	switch status {
	case http.StatusBadRequest:
		return connect.CodeInvalidArgument
	case http.StatusUnauthorized:
		return connect.CodeUnauthenticated
	case http.StatusForbidden:
		return connect.CodePermissionDenied
	case http.StatusNotFound:
		return connect.CodeNotFound
	case http.StatusConflict:
		return connect.CodeFailedPrecondition
	case http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		return connect.CodeResourceExhausted
	case http.StatusNotImplemented:
		return connect.CodeUnimplemented
	case http.StatusServiceUnavailable:
		return connect.CodeUnavailable
	case http.StatusGatewayTimeout:
		return connect.CodeDeadlineExceeded
	}
	if status >= 400 && status < 500 {
		return connect.CodeUnknown
	}
	return connect.CodeInternal
}

func twinErr(status int, doc map[string]any) error {
	msg, _ := doc["error"].(string)
	if msg == "" {
		msg = http.StatusText(status)
	}
	return connect.NewError(codeFor(status), errors.New(msg))
}

func (f *fleetService) call(ctx context.Context, peer, rpc string, vals map[string]string, query url.Values, body any) (int, map[string]any, error) {
	tw, ok := rpcTwins[rpc]
	if !ok {
		return 0, nil, connect.NewError(connect.CodeUnimplemented, errors.New(rpc+" has no HTTP twin"))
	}
	path := tw.Path
	for k, v := range vals {
		if v == "" {
			return 0, nil, connect.NewError(connect.CodeInvalidArgument, errors.New(k+" is required"))
		}
		path = strings.ReplaceAll(path, "{"+k+"}", url.PathEscape(v))
	}
	var rd io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, tw.Method, path, rd)
	if err != nil {
		return 0, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	req.URL.RawQuery = query.Encode()
	req.RemoteAddr = peer
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := &twinWriter{header: http.Header{}}
	f.mux.ServeHTTP(w, req)
	doc := map[string]any{}
	if err := json.Unmarshal(w.body.Bytes(), &doc); err != nil {
		return w.code, nil, connect.NewError(connect.CodeInternal, errors.New("twin route "+tw.Path+" did not return a JSON object"))
	}
	return w.code, doc, nil
}

func detailOf(doc map[string]any) (*structpb.Struct, error) {
	st, err := structpb.NewStruct(doc)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return st, nil
}

func strOf(doc map[string]any, key string) string {
	v, _ := doc[key].(string)
	return v
}

func placementOf(doc map[string]any) (*fleetv1.Placement, error) {
	st, err := detailOf(doc)
	if err != nil {
		return nil, err
	}
	return &fleetv1.Placement{
		PlacementId: strOf(doc, "placement_id"),
		Kind:        strOf(doc, "kind"),
		State:       strOf(doc, "state"),
		Hid:         strOf(doc, "hid"),
		Reason:      strOf(doc, "reason"),
		Detail:      st,
	}, nil
}

func (f *fleetService) Healthz(ctx context.Context, req *connect.Request[fleetv1.HealthzRequest]) (*connect.Response[fleetv1.HealthzResponse], error) {
	status, doc, err := f.call(ctx, req.Peer().Addr, "Healthz", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, twinErr(status, doc)
	}
	st, err := detailOf(doc)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&fleetv1.HealthzResponse{Ok: doc["ok"] == true, Detail: st}), nil
}

func (f *fleetService) ListHosts(ctx context.Context, req *connect.Request[fleetv1.ListHostsRequest]) (*connect.Response[fleetv1.ListHostsResponse], error) {
	status, doc, err := f.call(ctx, req.Peer().Addr, "ListHosts", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, twinErr(status, doc)
	}
	rows, _ := doc["hosts"].([]any)
	out := &fleetv1.ListHostsResponse{Schema: strOf(doc, "schema"), GeneratedAt: strOf(doc, "generated_at")}
	for _, row := range rows {
		h, ok := row.(map[string]any)
		if !ok {
			return nil, connect.NewError(connect.CodeInternal, errors.New("host row is not an object"))
		}
		st, err := detailOf(h)
		if err != nil {
			return nil, err
		}
		host := &fleetv1.Host{
			Hid:          strOf(h, "hid"),
			RegistryName: strOf(h, "registry_name"),
			State:        strOf(h, "state"),
			Liveness:     strOf(h, "liveness"),
			Excluded:     h["excluded"] != false,
			HeartbeatAt:  strOf(h, "heartbeat_at"),
			AgentVersion: strOf(h, "agent_version"),
			Detail:       st,
		}
		tags, _ := h["tags"].([]any)
		for _, tag := range tags {
			if s, ok := tag.(string); ok {
				host.Tags = append(host.Tags, s)
			}
		}
		out.Hosts = append(out.Hosts, host)
	}
	return connect.NewResponse(out), nil
}

func (f *fleetService) Heartbeat(ctx context.Context, req *connect.Request[fleetv1.HeartbeatRequest]) (*connect.Response[fleetv1.HeartbeatResponse], error) {
	if req.Msg.GetReport() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("report is required"))
	}
	status, doc, err := f.call(ctx, req.Peer().Addr, "Heartbeat", map[string]string{"hid": req.Msg.GetHid()}, nil, req.Msg.GetReport().AsMap())
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, twinErr(status, doc)
	}
	st, err := detailOf(doc)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&fleetv1.HeartbeatResponse{Detail: st}), nil
}

func (f *fleetService) ListPlacements(ctx context.Context, req *connect.Request[fleetv1.ListPlacementsRequest]) (*connect.Response[fleetv1.ListPlacementsResponse], error) {
	query := url.Values{}
	if states := req.Msg.GetStates(); len(states) > 0 {
		query.Set("state", strings.Join(states, ","))
	}
	if limit := req.Msg.GetLimit(); limit != 0 {
		query.Set("limit", strconv.Itoa(int(limit)))
	}
	status, doc, err := f.call(ctx, req.Peer().Addr, "ListPlacements", nil, query, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, twinErr(status, doc)
	}
	rows, _ := doc["placements"].([]any)
	out := &fleetv1.ListPlacementsResponse{Schema: strOf(doc, "schema")}
	for _, row := range rows {
		p, ok := row.(map[string]any)
		if !ok {
			return nil, connect.NewError(connect.CodeInternal, errors.New("placement row is not an object"))
		}
		pl, err := placementOf(p)
		if err != nil {
			return nil, err
		}
		out.Placements = append(out.Placements, pl)
	}
	return connect.NewResponse(out), nil
}

func (f *fleetService) GetPlacement(ctx context.Context, req *connect.Request[fleetv1.GetPlacementRequest]) (*connect.Response[fleetv1.GetPlacementResponse], error) {
	status, doc, err := f.call(ctx, req.Peer().Addr, "GetPlacement", map[string]string{"id": req.Msg.GetPlacementId()}, nil, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, twinErr(status, doc)
	}
	pl, err := placementOf(doc)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&fleetv1.GetPlacementResponse{Placement: pl}), nil
}

func (f *fleetService) Run(ctx context.Context, req *connect.Request[fleetv1.RunRequest]) (*connect.Response[fleetv1.RunResponse], error) {
	if req.Msg.GetSpec() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("spec is required"))
	}
	status, doc, err := f.call(ctx, req.Peer().Addr, "Run", nil, nil, req.Msg.GetSpec().AsMap())
	if err != nil {
		return nil, err
	}
	if strOf(doc, "placement_id") == "" {
		if status >= 400 {
			return nil, twinErr(status, doc)
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("run reply carries no placement_id"))
	}
	pl, err := placementOf(doc)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&fleetv1.RunResponse{HttpStatus: int32(status), Placement: pl}), nil
}
