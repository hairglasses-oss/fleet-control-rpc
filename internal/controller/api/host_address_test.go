package api

import (
	"fmt"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

func testCGNAT(c, d int) string {
	return fmt.Sprintf("%d.%d.%d.%d", 100, 64+c, d/256, d%256)
}

func TestHostReportTailnetIPComesFromWhois(t *testing.T) {
	ip2 := testCGNAT(1, 2)
	ip9 := testCGNAT(2, 9)
	cases := []struct {
		name    string
		nodeIP  string
		facts   map[string]string
		want    string
		present bool
	}{
		{"whois ip recorded when the report has none", ip2, nil, ip2, true},
		{"self-reported ip and magicdns replaced", ip2, map[string]string{"tailnet_ip": "192.0.2.7", "magicdns": "evil.example", "kernel": "k"}, ip2, true},
		{"v6 tailnet ip accepted", "fd7a:115c:a1e0::2", nil, "fd7a:115c:a1e0::2", true},
		{"non-tailnet whois ip clears the column", "192.0.2.4", map[string]string{"tailnet_ip": ip9}, "", true},
		{"empty whois ip clears the column", "", map[string]string{"tailnet_ip": ip9}, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.srv.Whois = StaticWhois{ip2: {Name: "studio-host-2", Tags: []string{"tag:agent-host"}, IP: c.nodeIP}}
			r.h = r.srv.Handler()
			rep := agent.HostReport{
				Schema: agent.SchemaHost, Hid: "node-2", Tag: "agent-host",
				Report: probe.Report{Schema: probe.Schema, Host: "node-2", Facts: c.facts},
			}
			if w := r.do("PUT", "/v1/hosts/node-2", ip2+":4000", rep); w.Code != 204 {
				t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
			}
			if len(r.store.applied) != 1 {
				t.Fatalf("applied %d reports", len(r.store.applied))
			}
			got, ok := r.store.applied[0].Report.Facts["tailnet_ip"]
			if ok != c.present || got != c.want {
				t.Fatalf("tailnet_ip = %q (present %v), want %q (present %v)", got, ok, c.want, c.present)
			}
			if dns, ok := r.store.applied[0].Report.Facts["magicdns"]; !ok || dns != "" {
				t.Fatalf("magicdns = %q (present %v), want cleared", dns, ok)
			}
			if c.facts["kernel"] != "" && r.store.applied[0].Report.Facts["kernel"] != "k" {
				t.Fatal("other facts must be kept")
			}
		})
	}
}

func TestTailnetIP(t *testing.T) {
	ip1 := testCGNAT(0, 1)
	ip254 := testCGNAT(63, 254)
	ip10 := testCGNAT(29, 80*256+54)
	for in, want := range map[string]string{
		ip1: ip1, ip254: ip254, " " + ip10 + " ": ip10,
		"::ffff:" + ip1: ip1, "fd7a:115c:a1e0::1": "fd7a:115c:a1e0::1",
		"100.128.0.1": "", "192.0.2.1": "", "fd7a:115c:a1e1::1": "", "nope": "", "": "",
	} {
		got, ok := tailnetIP(in)
		if got != want || ok != (want != "") {
			t.Errorf("tailnetIP(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestPreferV4(t *testing.T) {
	cases := map[string]struct {
		in   []string
		want string
	}{
		"v6 first":   {[]string{"fd7a:115c:a1e0::5/128", "198.51.100.5/32"}, "198.51.100.5"},
		"v4 only":    {[]string{"198.51.100.6/32"}, "198.51.100.6"},
		"v6 only":    {[]string{"fd7a:115c:a1e0::7/128"}, "fd7a:115c:a1e0::7"},
		"none":       {nil, ""},
		"blank kept": {[]string{" ", "198.51.100.8"}, "198.51.100.8"},
	}
	for name, c := range cases {
		if got := preferV4(c.in); got != c.want {
			t.Errorf("%s: preferV4(%v) = %q, want %q", name, c.in, got, c.want)
		}
	}
}
