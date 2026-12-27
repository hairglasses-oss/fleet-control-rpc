package tsauth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Shapes copied from `tailscale whois --json` on a live host.
const (
	whoisNode2  = `{"Node":{"ID":8691367311266788,"Name":"studio-host-2.example.invalid.","Tags":null},"UserProfile":{"LoginName":"user@example.com"}}`
	whoisRouter = `{"Node":{"ID":1,"Name":"example-lab-router.example.invalid.","Tags":["tag:lab","tag:router"]},"UserProfile":{}}`
	whoisAgent  = `{"Node":{"ID":2,"Name":"node-3.example.invalid.","Tags":["tag:agent-host"]},"UserProfile":{}}`
)

func TestParse(t *testing.T) {
	id, err := Parse("198.51.100.69", []byte(whoisNode2))
	if err != nil || id.Node != "studio-host-2" || id.FQDN != "studio-host-2.example.invalid" || id.Tags != nil || id.LoginName != "user@example.com" {
		t.Fatalf("%+v %v", id, err)
	}
	if _, err := Parse("192.0.2.1", []byte("peer not found\n")); !errors.Is(err, ErrNotTailnet) {
		t.Fatalf("want ErrNotTailnet, got %v", err)
	}
	if _, err := Parse("x", []byte(`{"Node":{}}`)); err == nil {
		t.Fatal("no Node.Name must be an error")
	}
}

func fake(m map[string]string) Whois {
	return func(_ context.Context, ip string) (Identity, error) {
		out, ok := m[ip]
		if !ok {
			return Identity{IP: ip}, ErrNotTailnet
		}
		if out == "ERR" {
			return Identity{IP: ip}, errors.New("socket closed")
		}
		return Parse(ip, []byte(out))
	}
}

func TestPolicy(t *testing.T) {
	w := fake(map[string]string{"198.51.100.11": whoisAgent, "198.51.100.22": whoisNode2, "198.51.100.33": whoisRouter, "198.51.100.44": "ERR"})
	tagsOnly := Policy{AllowTags: []string{"tag:agent-host"}}
	boot := Policy{AllowTags: []string{"tag:agent-host"}, AllowNodes: []string{"studio-host-2"}}
	cases := []struct {
		p    Policy
		addr string
		want bool
	}{
		{tagsOnly, "198.51.100.11:5000", true},  // tagged agent host
		{tagsOnly, "198.51.100.22:5000", false}, // untagged user node
		{boot, "198.51.100.22:5000", true},      // bootstrap allow
		{boot, "198.51.100.33:5000", false},     // tagged, wrong tags
		{boot, "192.0.2.9:5000", false},         // not tailnet
		{boot, "198.51.100.44:5000", false},     // whois failed -> deny
		{boot, "127.0.0.1:5000", false},         // loopback without dev flag
		{Policy{DevLoopback: true}, "127.0.0.1:5000", true},
		{boot, "garbage", false},
	}
	for _, c := range cases {
		d := c.p.Authenticate(context.Background(), w, c.addr)
		if d.Allowed != c.want {
			t.Errorf("%s: allowed=%v (%s), want %v", c.addr, d.Allowed, d.Reason, c.want)
		}
		if d.Reason == "" {
			t.Errorf("%s: every decision carries a reason", c.addr)
		}
	}
}

func TestCachedWhois(t *testing.T) {
	calls := 0
	inner := func(_ context.Context, ip string) (Identity, error) {
		calls++
		if ip == "198.51.100.11" {
			return Identity{IP: ip, Node: "node-1"}, nil
		}
		return Identity{IP: ip}, ErrNotTailnet
	}
	cached := CachedWhois(inner, 30*time.Second)

	id1, err := cached(context.Background(), "198.51.100.11")
	if err != nil || id1.Node != "node-1" || calls != 1 {
		t.Fatalf("first call: id=%v err=%v calls=%d", id1, err, calls)
	}

	id2, err := cached(context.Background(), "198.51.100.11")
	if err != nil || id2.Node != "node-1" || calls != 1 {
		t.Fatalf("cached call: id=%v err=%v calls=%d (expected 1)", id2, err, calls)
	}

	// Not tailnet is also cached
	_, err = cached(context.Background(), "192.0.2.1")
	if !errors.Is(err, ErrNotTailnet) || calls != 2 {
		t.Fatalf("err call: err=%v calls=%d", err, calls)
	}
	_, err = cached(context.Background(), "192.0.2.1")
	if !errors.Is(err, ErrNotTailnet) || calls != 2 {
		t.Fatalf("cached err call: err=%v calls=%d (expected 2)", err, calls)
	}
}

func TestTeammatePrecedenceOverAllowTagsAndAllowNodes(t *testing.T) {
	dualTaggedWSL := `{"Node":{"ID":91,"Name":"teammate-wsl.example.invalid.","Tags":["tag:agent-host","tag:wsl"]},"UserProfile":{}}`
	dualNamedNode := `{"Node":{"ID":92,"Name":"assoc-wsl.example.invalid.","Tags":["tag:agent-host"]},"UserProfile":{}}`
	w := fake(map[string]string{
		"192.0.2.51": dualTaggedWSL,
		"192.0.2.52": dualNamedNode,
		"192.0.2.1":  whoisAgent,
	})
	pol := Policy{
		AllowTags:     []string{"tag:agent-host"},
		AllowNodes:    []string{"assoc-wsl", "teammate-wsl"},
		TeammateTags:  []string{"tag:wsl"},
		TeammateNodes: []string{"assoc-wsl"},
	}

	dTag := pol.Authenticate(context.Background(), w, "192.0.2.51:41000")
	if !dTag.Allowed || !dTag.Teammate {
		t.Fatalf("dual-tagged wsl node bypassed teammate fence: %+v", dTag)
	}

	dNode := pol.Authenticate(context.Background(), w, "192.0.2.52:41000")
	if !dNode.Allowed || !dNode.Teammate {
		t.Fatalf("dual-listed teammate node bypassed teammate fence: %+v", dNode)
	}

	dFleet := pol.Authenticate(context.Background(), w, "192.0.2.1:41000")
	if !dFleet.Allowed || dFleet.Teammate {
		t.Fatalf("studio agent-host wrongly marked teammate: %+v", dFleet)
	}
}
