package probe

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// objProbeTimeout bounds the one unauthenticated request per probe tick. The
// agent probes every 60 s, so the label is at most one tick old and no further
// cache is kept.
const objProbeTimeout = "3"

// objEndpoint is one services.garage.endpoints row of the services mirror.
type objEndpoint struct {
	Host       string   `json:"host"`
	URL        string   `json:"url"`
	Site       string   `json:"site"`
	ServesSite []string `json:"serves_sites"`
}

// objMirror is the part of fleet.services.v1 this collector reads.
type objMirror struct {
	Services struct {
		Garage struct {
			Endpoints []objEndpoint `json:"endpoints"`
		} `json:"garage"`
	} `json:"services"`
}

// pickObjEndpoint applies the mirror's endpoint rule: a host that runs an
// endpoint uses its own; any other host uses the endpoint whose serves_sites
// contains its configured site. No match is "site unknown": the probe never
// falls back to another site's endpoint (cross-site throughput was far lower).
func pickObjEndpoint(eps []objEndpoint, selfNames []string, site string) (objEndpoint, bool) {
	for _, e := range eps {
		for _, n := range selfNames {
			if n != "" && e.Host == n {
				return e, true
			}
		}
	}
	if site != "" {
		for _, e := range eps {
			for _, s := range e.ServesSite {
				if s == site {
					return e, true
				}
			}
		}
	}
	return objEndpoint{}, false
}

// collectObj decides whether st.obj (the Garage S3 service) is usable from
// this host: the services mirror names an endpoint for this host or its site,
// and one unauthenticated HTTPS request to it gets an HTTP answer below 500
// (Garage answers 403 to an anonymous request; no key is read or sent).
// It is a network service, not a mount, and is decided apart from /proc/mounts.
// With no ServicesPath it does nothing and sets no fact.
func collectObj(ctx context.Context, src Source, o Options, facts map[string]string) (ok bool, detail string) {
	if o.ServicesPath == "" {
		return false, ""
	}
	set := func(state string) (bool, string) {
		facts["st.obj_state"] = state
		return state == "ok", state
	}
	body, err := src.ReadFile(o.ServicesPath)
	if err != nil {
		return set("unknown: services mirror unreadable")
	}
	var m objMirror
	if err := json.Unmarshal(body, &m); err != nil {
		return set("unknown: services mirror unparsable")
	}
	eps := m.Services.Garage.Endpoints
	if len(eps) == 0 {
		return set("no endpoint in the services mirror")
	}
	names := []string{o.Hostname}
	if b, err := src.ReadFile("/etc/hostname"); err == nil {
		names = append(names, strings.TrimSpace(string(b)))
	}
	ep, found := pickObjEndpoint(eps, names, o.Site)
	if !found {
		return set("site unknown: no endpoint on this host and no site match")
	}
	u, err := url.Parse(ep.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return set("endpoint url rejected (want https, no userinfo)")
	}
	facts["st.obj_endpoint"] = u.Host
	out, err := src.Run(ctx, "curl", "-sS", "-o", "/dev/null", "-m", objProbeTimeout, "-w", "%{http_code}", u.Scheme+"://"+u.Host+"/")
	code, convErr := strconv.Atoi(strings.TrimSpace(string(out)))
	if convErr == nil && code > 0 {
		facts["st.obj_http"] = strconv.Itoa(code)
	}
	switch {
	case convErr != nil || code <= 0:
		if err != nil {
			return set("unreachable: request failed")
		}
		return set("unreachable: no http status")
	case code >= 500:
		return set("unreachable: http " + strconv.Itoa(code))
	}
	return set("ok")
}
