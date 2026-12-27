package api

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

// ParseMetricsCIDRs parses the -metrics-allow-cidrs / FCP_METRICS_ALLOW_CIDRS
// value: a comma-separated list of IPv4 CIDRs. It fails closed: an empty
// element, a malformed CIDR, an IPv6 prefix or a /0 is an error, never skipped.
// The empty string (after trimming) is the default and yields a nil list,
// which admits nothing.
func ParseMetricsCIDRs(s string) ([]netip.Prefix, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("metrics allow cidrs: empty element in %q", s)
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("metrics allow cidrs: bad CIDR %q: %v", part, err)
		}
		if !p.Addr().Is4() {
			return nil, fmt.Errorf("metrics allow cidrs: %q is not an IPv4 CIDR (IPv6 is not supported)", part)
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("metrics allow cidrs: %q would admit every source address", part)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// metricsAdmitted reports whether r may be served without tailscale whois: the
// method is GET or HEAD, the path is exactly /metrics, and the source IP is in
// Server.MetricsAllow. /metrics emits only fixed-enum labels (see
// accounting.WritePrometheus), which is the reason this one route is safe to
// expose to a network that has no tailnet identity (k3s pod proxy). Only
// r.RemoteAddr is consulted, never a forwarding header.
func (s *Server) metricsAdmitted(r *http.Request) bool {
	if len(s.MetricsAllow) == 0 {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.URL == nil || r.URL.Path != "/metrics" {
		return false
	}
	ip, err := netip.ParseAddr(hostOf(r.RemoteAddr))
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, p := range s.MetricsAllow {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
