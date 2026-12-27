// Command fleet-controller is the FCP multi-host controller: one SQLite store, /v1 on :8080 behind tailscale whois,
// a lease-expiry ticker, and an evidence log of every placement decision.
//
// It does nothing unless FCP_MULTIHOST is exactly "1" in its environment:
// with the flag unset it prints one line and exits 0, so an accidental start
// is today's single-host behaviour.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/api"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/delivery"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/drain"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/evidence"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/launch"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/notify"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/place"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/registry"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/relayrev"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/tick"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/hostfence"
)

const (
	defaultRegistry = "registry/hosts.yaml"
	defaultServices = "services/fleet-services.json"
	defaultEvidence = "evidence"
	tickEvery       = 15 * time.Second
)

func defaultStatePath() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "fleet-control-rpc", "controller.sqlite")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", "controller.sqlite")
	}
	return filepath.Join(home, ".local", "state", "fleet-control-rpc", "controller.sqlite")
}

// defaultSteerHalt is hg_steer_policy's default HALT path, honouring
// HG_FLEET_HALT_FILE as hg-fleet-halt does.
func defaultSteerHalt() string {
	if p := os.Getenv("HG_FLEET_HALT_FILE"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "fleet-steer", "HALT")
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the process entry: it ties the run to SIGINT and SIGTERM.
func run(args []string, stdout, stderr *os.File) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runCtx(ctx, args, stdout, stderr)
}

func runCtx(ctx context.Context, args []string, stdout, stderr *os.File) int {
	if !api.FlagEnabled() {
		fmt.Fprintln(stdout, "fleet-controller: FCP_MULTIHOST is not \"1\"; multi-host control plane disabled, exiting 0")
		return 0
	}
	if err := hostfence.Validate(); err != nil {
		fmt.Fprintf(stderr, "fleet-controller: refusing to start: host exclusion configuration is unusable: %v\n", err)
		return 1
	}
	if !hostfence.Configured() {
		fmt.Fprintf(stderr, "fleet-controller: WARNING: neither %s nor %s is set; only the built-in generic mesh exclusion prefixes apply. Add this deployment's own fenced host prefixes or those hosts are not excluded by the mesh policy.\n", hostfence.EnvPrefixes, hostfence.EnvPrefixesFile)
	}
	fs := flag.NewFlagSet("fleet-controller", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":8080", "address to serve /v1 on")
	dbPath := fs.String("db", defaultStatePath(), "sqlite store path")
	regPath := fs.String("registry", defaultRegistry, "host registry YAML (hosts.yaml)")
	svcPath := fs.String("services", defaultServices, "services/fleet-services.json served by GET /v1/services")
	evDir := fs.String("evidence", defaultEvidence, "directory for placement-<date>.log evidence lines")
	rcDir := fs.String("receipts", place.DefaultReceiptDir, "fleet-host-verify receipt directory (<dir>/<hid>/latest.json)")
	admitS6 := fs.Bool("admit-s6-only-receipts", os.Getenv("FLEET_CONTROLLER_ADMIT_S6_ONLY") == "1",
		"accept a MISMATCH receipt whose only mismatches are the boot-chain rows; default off, env FLEET_CONTROLLER_ADMIT_S6_ONLY=1")
	receiptRepo := fs.String("receipt-repo", os.Getenv("FCP_RECEIPT_REPO"),
		"fleet-host checkout whose origin/main must contain a receipt's repo_head; empty = shape-only provenance check; env FCP_RECEIPT_REPO")
	relayHosts := fs.String("relay-hosts", os.Getenv("FCP_RELAY_HOSTS"),
		"comma-separated hosts (hid, registry name or ssh alias, case-insensitive) that run a fleet-mesh relay; other agent-hosts are not polled and read relay not_applicable. Empty = poll every agent-host. env FCP_RELAY_HOSTS")
	devWhois := fs.String("dev-whois", "", "DEV ONLY: treat every request as this node name with tag:agent-host (loopback tests); empty = tailscale whois")
	metricsCIDRs := fs.String("metrics-allow-cidrs", os.Getenv("FCP_METRICS_ALLOW_CIDRS"),
		"comma-separated IPv4 CIDRs whose GET/HEAD /metrics is served without tailscale whois (k3s pod proxy, e.g. 192.0.2.0/24); empty = whois on every route; env FCP_METRICS_ALLOW_CIDRS")
	steerHalt := fs.String("fleet-steer-halt-file", defaultSteerHalt(),
		"harness HALT file (bin/hg-fleet-halt) that POST /v1/run also honours; present = refuse new placements, unreadable = refuse; empty = not consulted")
	maxSessPerCPU := fs.Float64("max-sessions-per-cpu", 0,
		"per-host live session cap for placement, as sessions per CPU (cap = ceil(value * nproc)); 0 = off. A stale session list never rejects a host")
	restoreDrill := fs.Bool("restore-drill", false,
		"boot read-only on a restored copy of the store for restore-drill.sh --boot: --listen must be loopback, no ticker, no launcher, no notifier, no relay poller, only GET and HEAD are served")
	receiptDir := fs.String("backup-receipt-dir", "",
		"directory holding backup-latest.json and backup-drill-latest.json for GET /v1/fleet store_backup; empty = the directory of --db")
	preempt := fs.Bool("preempt", os.Getenv("FCP_PREEMPT") == "1",
		"priority preemption: the queue pass may stop one running preemptible job per pass for a queued request of priority >= the job's + 10; default off, env FCP_PREEMPT=1")
	sessionDeadline := fs.Bool("session-deadline", os.Getenv("FCP_SESSION_DEADLINE") == "1",
		"session-deadline enforcement: agents launch with a 72 h scope backstop and the tick stops a RUNNING agent past its soft deadline (12 h unless renewed), at most 3 per pass; default off (deadlines only shown and counted), env FCP_SESSION_DEADLINE=1. Every host agent must support agent runtime_max_s first")
	otelEndpoint := fs.String("otel-endpoint", os.Getenv("FCP_OTEL_HTTP_ENDPOINT"),
		"OTLP HTTP base endpoint (192.0.2.10:4318) for periodic metrics and traces export; empty = disabled")
	otelPushEvery := fs.Duration("otel-push-interval", 60*time.Second,
		"OTLP HTTP push interval when --otel-endpoint is set")
	cfAccessAUD := fs.String("cf-access-aud", os.Getenv("FCP_CF_ACCESS_AUD"),
		"comma-separated Cloudflare Access AUD tags for origin-side Cf-Access-Jwt-Assertion verification; empty = disabled; env FCP_CF_ACCESS_AUD")
	cfAccessTeam := fs.String("cf-access-team-domain", os.Getenv("FCP_CF_ACCESS_TEAM_DOMAIN"),
		"Cloudflare Access team domain (e.g. example.cloudflareaccess.com) for JWKS & issuer verification; env FCP_CF_ACCESS_TEAM_DOMAIN")
	cfAccessJWKS := fs.String("cf-access-jwks-url", os.Getenv("FCP_CF_ACCESS_JWKS_URL"),
		"override Cloudflare Access JWKS URL (defaults to https://<team-domain>/cdn-cgi/access/certs); env FCP_CF_ACCESS_JWKS_URL")
	cfAccessTunnelNodes := fs.String("cf-access-tunnel-nodes", os.Getenv("FCP_CF_ACCESS_TUNNEL_NODES"),
		"comma-separated tailnet node names of cloudflared tunnel connectors (e.g. cloud-1,cloud-edge-1); env FCP_CF_ACCESS_TUNNEL_NODES")
	cfAccessTunnelHosts := fs.String("cf-access-tunnel-hosts", os.Getenv("FCP_CF_ACCESS_TUNNEL_HOSTS"),
		"comma-separated hostnames gated through Cloudflare Access (default rpc.example.com when Access is enabled); env FCP_CF_ACCESS_TUNNEL_HOSTS")
	cfAccessStrictNodes := fs.Bool("cf-access-strict-tunnel-nodes", os.Getenv("FCP_CF_ACCESS_STRICT_TUNNEL_NODES") == "1",
		"require Cf-Access-Jwt-Assertion on every request from --cf-access-tunnel-nodes; env FCP_CF_ACCESS_STRICT_TUNNEL_NODES=1")
	if err := fs.Parse(args); err != nil {
		return 64
	}
	logger := log.New(stderr, "fleet-controller ", log.LstdFlags|log.LUTC)
	if *restoreDrill {
		if err := loopbackListen(*listen); err != nil {
			logger.Printf("restore drill: %v", err)
			return 64
		}
	}
	comp := componentsFor(*restoreDrill)
	if v := *maxSessPerCPU; v < 0 || v > 64 || v != v {
		logger.Printf("--max-sessions-per-cpu must be from 0 to 64, got %v", v)
		return 64
	}
	limits := place.Limits{MaxSessionsPerCPU: *maxSessPerCPU}
	logger.Printf("placement limits: max-sessions-per-cpu=%g (0 = off)", limits.MaxSessionsPerCPU)
	// Parsed before anything is opened: a bad list is a startup error, never ignored.
	metricsAllow, err := api.ParseMetricsCIDRs(*metricsCIDRs)
	if err != nil {
		logger.Printf("%v", err)
		return 64
	}
	if len(metricsAllow) > 0 {
		logger.Printf("metrics: GET/HEAD /metrics from %v is served without tailscale whois", metricsAllow)
	}
	accessCfg, err := api.ParseAccessConfig(*cfAccessAUD, *cfAccessTeam, *cfAccessJWKS, *cfAccessTunnelNodes, *cfAccessTunnelHosts, *cfAccessStrictNodes)
	if err != nil {
		logger.Printf("%v", err)
		return 64
	}
	var accessVerifier *api.AccessVerifier
	if accessCfg != nil {
		accessVerifier, err = api.NewAccessVerifier(*accessCfg)
		if err != nil {
			logger.Printf("%v", err)
			return 64
		}
		logger.Printf("cf-access: origin-side JWT verification enabled (hosts=%v tunnel_nodes=%v strict_nodes=%v)", accessCfg.TunnelHosts, accessCfg.TunnelNodes, accessCfg.StrictTunnelNodes)
	}

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		logger.Printf("store: %v", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	// Restore drill: the registry is not read and no host row is added or folded,
	// so the host count the drill compares is the copy's own.
	var hosts []model.RegistryHost
	var excl exclude.Policy
	if comp.RegistrySync {
		hosts, err = registry.Load(*regPath)
		if err != nil {
			logger.Printf("registry: %v", err)
			return 1
		}
		now := time.Now().UTC()
		for _, h := range hosts {
			if err := st.EnsureHost(ctx, h, now); err != nil {
				logger.Printf("registry host %s: %v", h.Hid, err)
				return 1
			}
		}
		logger.Printf("registry: %d hosts from %s", len(hosts), *regPath)
		// Retire rows left by a registry rename (an old hid now only an alias). A
		// failure is logged and never stops startup.
		folds, err := st.FoldRegistryAliases(ctx, hosts, now)
		for _, r := range folds {
			logger.Printf("registry fold: hid=%s canonical=%s action=%s reason=%s", r.Hid, r.Canonical, r.Action, r.Reason)
		}
		if err != nil {
			logger.Printf("registry fold: %v", err)
		}
		excl = exclude.FromRegistry(hosts)
		logger.Printf("placement exclusion: compiled-in %v; registry-excluded %d: %v", exclude.Names(), len(excl.Excluded()), excl.Excluded())
	}

	backupReceiptDir := *receiptDir
	if backupReceiptDir == "" {
		backupReceiptDir = filepath.Dir(*dbPath)
	}
	services := api.NewServicesFile(*svcPath)
	if _, gen, ok := services.Current(); ok {
		logger.Printf("services: %s generated_at=%s", *svcPath, gen)
	} else {
		logger.Printf("services: %s absent or invalid; GET /v1/services answers 503", *svcPath)
	}
	if comp.ServicesReload {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-hup:
					if err := services.Reload(); err != nil {
						logger.Printf("services reload: %v", err)
					} else {
						logger.Printf("services reloaded")
					}
				}
			}
		}()
	}

	if *restoreDrill {
		return serveDrill(ctx, logger, drillConfig{
			Listen: *listen, Store: st, Services: services, MetricsAllow: metricsAllow,
			Access: accessVerifier, SteerHalt: *steerHalt, ReceiptDir: backupReceiptDir, DevWhois: *devWhois,
		})
	}

	var whois api.Whois = api.ExecWhois{Runner: agent.RealRunner{Timeout: 10 * time.Second}}
	if *devWhois != "" {
		logger.Printf("WARNING: --dev-whois=%s: every caller is treated as that node; never run this on a tailnet-exposed listener", *devWhois)
		whois = devAll{name: *devWhois}
	}

	ev := &evidence.Log{Dir: *evDir, Now: func() time.Time { return time.Now().UTC() }}
	rcDirV := *rcDir
	pol := place.ReceiptPolicy{AdmitS6Only: *admitS6}
	if *receiptRepo != "" {
		pol.HeadKnown = place.GitHeadKnown(*receiptRepo, "origin/main", place.ExecHeadRunner, time.Now)
	}
	logger.Printf("receipt policy: admit-s6-only=%v provenance=required repo_head-landed-in=%q", pol.AdmitS6Only, *receiptRepo)
	readRC := func(at time.Time) func(hid string) place.Receipt {
		return func(hid string) place.Receipt { return place.ReadReceiptPolicy(rcDirV, hid, at, pol) }
	}
	srv := &api.Server{
		Store:              st,
		Exclude:            excl,
		FleetSteerHaltFile: *steerHalt,
		Launcher:           &launch.SSH{Runner: launch.ExecInputRunner{Timeout: 60 * time.Second}, Exclude: excl},
		Placer: placer(func(snaps []model.HostSnapshot, req model.Request, at time.Time) model.Decision {
			return place.DecideLimited(snaps, req, at, readRC(at), excl, limits)
		}),
		Aliases:      api.RegistryAliases(hosts),
		Teammates:    api.TeammatesFromRegistry(hosts),
		Whois:        whois,
		Access:       accessVerifier,
		Services:     services,
		MetricsAllow: metricsAllow,
		Now:          func() time.Time { return time.Now().UTC() },
		Flag:         api.FlagEnabled,
		Evidence: func(p model.Placement) {
			if err := ev.Append(p); err != nil {
				logger.Printf("evidence: %v", err)
			}
		},
		Logf:             logger.Printf,
		BackupReceiptDir: backupReceiptDir,
		Preempt:          *preempt,
		SessionDeadline:  *sessionDeadline,
	}
	logger.Printf("priority preemption: %v", *preempt)

	// Drain notifier: tells the sessions on a draining or mobile host
	// that no new placements will land there. It only posts messages to the
	// host's fleet-mesh relay; it never stops or signals anything.
	fromHost, herr := os.Hostname()
	if herr != nil || fromHost == "" {
		fromHost = "fleet-controller"
		logger.Printf("drain: hostname unreadable (%v); relays will refuse messages whose from_host is not this node", herr)
	}
	tel := controller.NewTelemetry(controller.TelemetryOptions{
		ServiceName:  "fleet-controller",
		Host:         fromHost,
		OTLPEndpoint: *otelEndpoint,
	})
	srv.Placer = placer(func(snaps []model.HostSnapshot, req model.Request, at time.Time) model.Decision {
		dec := place.DecideLimited(snaps, req, at, readRC(at), excl, limits)
		tel.RecordPlacementDecision(dec.Chosen != "")
		return dec
	})
	drainHTTP := &http.Client{Timeout: 10 * time.Second}
	// Notice delivery ledger: every drain and completion post is recorded
	// with the relay's verdict and wire msg_id, and the tick polls that relay's
	// /v1/status/{msg_id} for the receiving session's own status frame. It
	// observes sends only: a failure here never blocks or repeats a send.
	notices := &delivery.Ledger{
		Store: st,
		Get: httpGet(&http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}),
		Now:  func() time.Time { return time.Now().UTC() },
		Logf: logger.Printf,
	}
	var noticesRunning atomic.Bool
	dn := &drain.Notifier{
		Store:     st,
		Post:      httpPost(drainHTTP),
		RelayPort: drain.DefaultRelayPort,
		FromHost:  fromHost,
		Now:       func() time.Time { return time.Now().UTC() },
		Logf:      logger.Printf,
		Evidence: func(e drain.Event) {
			if err := ev.AppendEvent("drain", e); err != nil {
				logger.Printf("evidence: drain: %v", err)
			}
			if e.Verdict != drain.VerdictSkipped { // a skip posted nothing
				ref := e.Hid
				if e.SessionID != "" {
					ref += "/" + e.SessionID
				}
				notices.Record(context.Background(), model.NoticeDrain, ref, e.MsgID, e.Relay, e.Verdict, e.At)
			}
		},
	}
	var drainRunning atomic.Bool

	// Completion notifier: one plain-text message to a job's holder when
	// its exit receipt first settles the placement. Off the heartbeat request;
	// it only posts to a relay and changes no placement, lease or ledger row.
	cn := &notify.Completion{
		Store:     st,
		Post:      httpPost(drainHTTP),
		RelayPort: drain.DefaultRelayPort,
		FromHost:  fromHost,
		Now:       func() time.Time { return time.Now().UTC() },
		Logf:      logger.Printf,
		Evidence: func(e notify.Event) {
			if err := ev.AppendEvent("completion", e); err != nil {
				logger.Printf("evidence: completion: %v", err)
			}
			if e.Verdict != drain.VerdictSkipped {
				notices.Record(context.Background(), model.NoticeCompletion, e.PlacementID, e.MsgID, e.Relay, e.Verdict, e.At)
			}
		},
	}
	srv.OnJobExit = func(p model.Placement, r accounting.ExitReceipt) {
		tel.RecordJobExit(r.ExitCode)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cn.JobExited(ctx, p, r)
		}()
	}

	// Relay build observer: reads each agent-host relay's /metrics on the tick,
	// at most once per 5 min per host, off the ticker goroutine. /v1/hosts only
	// reads its in-memory result.
	relayPolls := &relayrev.Counter{}
	relayPoll := &relayrev.Poller{
		Store: st,
		Polls: relayPolls,
		Fetch: relayrev.HTTPFetch(&http.Client{
			Timeout: relayrev.DefaultTimeout,
			// A relay answers /metrics itself; never follow it elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}),
		Exclude:  excl.Check,
		Enrolled: relayrev.ParseEnrolled(*relayHosts),
		Aliases:  srv.Aliases,
		Now:      func() time.Time { return time.Now().UTC() },
		Logf:     logger.Printf,
	}
	if n := len(relayPoll.Enrolled); n > 0 {
		logger.Printf("relay: polling %d enrolled host name(s); other agent-hosts read not_applicable", n)
	}
	srv.Relay = relayPoll
	srv.RelayPolls = relayPolls
	var relayRunning atomic.Bool

	tk := &tick.Ticker{
		Store: st,
		Now:   func() time.Time { return time.Now().UTC() },
		Logf:  logger.Printf,
		// One Check at a time, off the ticker goroutine: a relay that hangs for
		// its 10 s timeout must not delay lease expiry.
		OnTick: func(ctx context.Context) {
			// Receipt -> verified_at/state. Runs on the ticker goroutine:
			// it is one file read and at most two row writes per host.
			at := time.Now().UTC()
			lines, err := place.SyncVerification(ctx, st, readRC(at), at)
			tel.RecordTick(err)
			for _, l := range lines {
				logger.Printf("%s", l)
			}
			if err != nil {
				logger.Printf("%v", err)
			}
			// Maintenance windows: drain at drain time, release at the end.
			// A few row reads and at most two writes per window, so it runs
			// here, before the queue pass sees the hosts.
			srv.MaintenanceTick(ctx)
			// Queued admission: one pass at a time in its own goroutine, so
			// a slow launcher never delays lease expiry.
			srv.QueueTick(ctx)
			// Session deadlines: nothing unless --session-deadline; then
			// one pass at a time in its own goroutine.
			srv.SessionDeadlineTick(ctx)
			if relayRunning.CompareAndSwap(false, true) {
				go func() {
					defer relayRunning.Store(false)
					if err := relayPoll.Poll(ctx); err != nil && ctx.Err() == nil {
						logger.Printf("relayrev: %v", err)
					}
				}()
			}
			if noticesRunning.CompareAndSwap(false, true) {
				go func() {
					defer noticesRunning.Store(false)
					res, err := notices.Tick(ctx)
					if err != nil && ctx.Err() == nil {
						logger.Printf("delivery: %v", err)
					}
					if res.Reported > 0 || res.Failed > 0 {
						logger.Printf("delivery: polled=%d receiver_reported=%d no_frame=%d failed=%d", res.Polled, res.Reported, res.NoFrame, res.Failed)
					}
				}()
			}
			if !drainRunning.CompareAndSwap(false, true) {
				return
			}
			go func() {
				defer drainRunning.Store(false)
				if err := dn.Check(ctx); err != nil {
					logger.Printf("drain: %v", err)
				}
			}()
		},
		OnExpired: func(ls []model.Lease) {
			tel.RecordLeaseExpiries(len(ls))
			for _, l := range ls {
				logger.Printf("lease expired: hid=%s slot=%d placement=%s unit=%s (lease retired; its seat stays fenced while the placement is active; process untouched)", l.Hid, l.SlotIndex, l.PlacementID, l.Unit)
			}
		},
		OnOffline: func(hids []string) {
			tel.RecordHostsOffline(len(hids))
			for _, h := range hids {
				logger.Printf("host offline: %s (no heartbeat for %s)", h, model.HostOfflineAfter)
			}
		},
	}
	go tk.Run(ctx, tickEvery)
	go tel.RunExporter(ctx, *otelPushEvery)

	httpSrv := api.NewHTTPServer(*listen, tel.WrapHandler(srv.Handler()))
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.ListenAndServe() }()
	logger.Printf("listening on %s (FCP_MULTIHOST=1, h2c enabled)", *listen)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		logger.Printf("stopped")
		return 0
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Printf("serve: %v", err)
			return 1
		}
		return 0
	}
}

// components says which background parts of the controller are built. The
// normal controller builds all of them; a restore drill builds none.
//
// Each part and what it would do on a restored copy (read from this file's
// normal path, which the drill path in serveDrill never reaches):
//   - RegistrySync: registry.Load, st.EnsureHost and st.FoldRegistryAliases
//     write host rows, so the copy's host count would stop being the copy's own.
//   - ServicesReload: the SIGHUP goroutine; not needed, no reload signal comes.
//   - Launcher: launch.SSH runs ssh and systemd-run on fleet hosts.
//   - Placer: placement decisions exist only to feed POST /v1/run.
//   - Evidence: appends placement and drain lines to disk.
//   - DrainNotifier: dn.Check posts messages to fleet-mesh relays.
//   - Completion: cn posts a message to a job holder on its relay.
//   - RelayPoller: relayPoll fetches every agent-host relay /metrics over HTTP.
//   - Ticker: tick.Ticker expires leases, syncs verification receipts into host
//     rows, runs srv.QueueTick (which can launch queued placements) and starts
//     the drain and relay goroutines above.
type components struct {
	RegistrySync, ServicesReload, Launcher, Placer, Evidence, DrainNotifier, Completion, RelayPoller, Ticker bool
}

// componentsFor returns the part list for a normal run or a restore drill.
func componentsFor(restoreDrill bool) components {
	if restoreDrill {
		return components{}
	}
	return components{true, true, true, true, true, true, true, true, true}
}

// loopbackListen accepts only a literal loopback IP and port: 127.0.0.1:<port>
// or [::1]:<port>. A name (localhost) or an empty or wildcard host is refused,
// so a restored copy is never served on an address another host can reach.
func loopbackListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--listen %q must be 127.0.0.1:<port> or [::1]:<port>", addr)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--listen %q is not a loopback address; the drill serves 127.0.0.1 or [::1] only", addr)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("--listen %q has a bad port", addr)
	}
	return nil
}

// readOnly lets only GET and HEAD through. Everything else answers 405 before
// the flag or whois middleware sees it.
func readOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"restore drill: read-only"}` + "\n"))
	})
}

// drillConfig is what the restore drill takes from the normal startup: the
// opened store (migrations already ran on the copy) and plain read settings.
type drillConfig struct {
	Listen       string
	Store        *store.Store
	Services     *api.ServicesFile
	MetricsAllow []netip.Prefix
	Access       *api.AccessVerifier
	SteerHalt    string
	ReceiptDir   string
	DevWhois     string
}

// serveDrill serves the restored copy read-only. It builds only api.Server over
// the store: no ticker, launcher, placer, evidence log, drain or completion
// notifier, relay poller or reload goroutine (see components). The server's
// Launcher, Placer, Evidence and OnJobExit stay nil, and readOnly keeps every
// route that could reach them off the wire.
func serveDrill(ctx context.Context, logger *log.Logger, c drillConfig) int {
	name := c.DevWhois
	if name == "" {
		// tailscale whois cannot name a loopback caller, so without this every
		// request, healthz included, would answer 403.
		name = "restore-drill"
	}
	srv := &api.Server{
		Store:              c.Store,
		FleetSteerHaltFile: c.SteerHalt,
		Whois:              devAll{name: name},
		Access:             c.Access,
		Services:           c.Services,
		MetricsAllow:       c.MetricsAllow,
		Now:                func() time.Time { return time.Now().UTC() },
		Flag:               api.FlagEnabled,
		Logf:               logger.Printf,
		BackupReceiptDir:   c.ReceiptDir,
	}
	httpSrv := api.NewHTTPServer(c.Listen, readOnly(srv.Handler()))
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.ListenAndServe() }()
	logger.Printf("restore drill mode: read-only, no ticker, no launcher")
	logger.Printf("listening on %s (FCP_MULTIHOST=1, h2c enabled)", c.Listen)
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		logger.Printf("stopped")
		return 0
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Printf("serve: %v", err)
			return 1
		}
		return 0
	}
}

// httpPost adapts an http.Client to drain.Notifier.Post: one JSON POST, the
// status and the reply body, capped at 64 KiB. A longer reply is truncated
// with a nil error, not reported as one: the cut body does not decode as a
// relay result, so the notifier records UNKNOWN for that session (an exchange
// that completed with an unreadable answer), never UNREACHABLE. An error while
// reading within the cap is returned as an error.
func httpGet(c *http.Client) func(context.Context, string) (int, []byte, error) {
	return func(ctx context.Context, url string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return 0, nil, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return resp.StatusCode, nil, err
		}
		return resp.StatusCode, b, nil
	}
}

func httpPost(c *http.Client) func(context.Context, string, []byte) (int, []byte, error) {
	return func(ctx context.Context, url string, body []byte) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return resp.StatusCode, nil, err
		}
		return resp.StatusCode, b, nil
	}
}

// placer adapts a function to api.Placer.
type placer func([]model.HostSnapshot, model.Request, time.Time) model.Decision

func (p placer) Decide(snaps []model.HostSnapshot, req model.Request, now time.Time) model.Decision {
	return p(snaps, req, now)
}

// devAll is the --dev-whois identity: one fixed agent-host node for every
// caller. It exists for loopback tests of the full HTTP path and is never the
// default.
type devAll struct{ name string }

func (d devAll) Whois(context.Context, string) (api.Node, error) {
	return api.Node{Name: d.name, Tags: []string{"tag:agent-host"}, IP: "127.0.0.1"}, nil
}

// The real store must satisfy the optional lock:repo contract the api checks.
var _ api.RepoLocker = (*store.Store)(nil)
