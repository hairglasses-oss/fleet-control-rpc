package mcp

import (
	"net/http"
	"sync"
	"testing"
)

// TestClientConcurrentInit pins the fix for the data race fcp found under -race:
// RelayStatus probes relays from several goroutines and each calls client(), whose
// lazy default used to write m.Client without a lock. Run with -race to be meaningful.
func TestClientConcurrentInit(t *testing.T) {
	m := &Mesh{}
	const n = 16
	got := make([]*http.Client, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = m.client()
		}(i)
	}
	wg.Wait()
	for i, c := range got {
		if c == nil || c != got[0] {
			t.Fatalf("goroutine %d got client %p, want the single shared %p", i, c, got[0])
		}
	}
}

// TestClientKeepsCallerClient: a Client set by the caller is never replaced by the default.
func TestClientKeepsCallerClient(t *testing.T) {
	own := &http.Client{}
	m := &Mesh{Client: own}
	if c := m.client(); c != own {
		t.Fatalf("client() = %p, want the caller's %p", c, own)
	}
}
