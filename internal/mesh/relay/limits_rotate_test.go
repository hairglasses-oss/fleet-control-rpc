package relay

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Red control: one authenticated node rotating from_session must stay
// inside one limit. Written against the pre-fix API so it can fail there.
func TestRotatingFromSessionStillLimited(t *testing.T) {
	f := newFix(t, nil, nil)
	go func() {
		for range f.got {
		}
	}()
	f.r.limits = NewLimits(10*time.Second, 3, time.Hour)
	accepted, limited := 0, 0
	for i := 0; i < 30; i++ {
		in := Inbound{FromHost: "node-1", FromSession: fmt.Sprintf("rot-%d", i), FromName: "orch", Body: fmt.Sprintf("m%d", i)}
		res, code := f.r.Deliver(context.Background(), "sid-a", in)
		switch code {
		case 202:
			accepted++
		case 429:
			limited++
		default:
			t.Fatalf("unexpected %d %+v", code, res)
		}
	}
	if limited == 0 || accepted > 6 {
		t.Fatalf("rotating from_session bypassed the limiter: accepted=%d limited=%d (want accepted<=6)", accepted, limited)
	}
}
