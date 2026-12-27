// Package api serves the controller's /v1 HTTP surface: hosts, sessions, services, placements, POST /v1/run and POST
// /v1/gang (all-or-nothing gang placement).
//
// Every route is gated twice before a handler runs: the FCP_MULTIHOST flag
// (off answers 503) and a tailscale whois on the source address (an
// unknown node answers 403). Writes from a host additionally require the
// node to carry tag:agent-host and to resolve to the host id in the path.
//
// The Evidence callback receives Request.Env and the launch argv, which may carry env values; the evidence writer redacts.
//
// The package depends on model and agent only; the store and the placement
// engine are injected through model.Store and Placer so it never imports them.
package api
