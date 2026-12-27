package place

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// HeadRunner runs `git -C repo merge-base --is-ancestor head ref` and returns
// its exit code (0 ancestor, 1 not) or an error when git could not answer.
type HeadRunner func(ctx context.Context, repo, head, ref string) (int, error)

// ExecHeadRunner is the real HeadRunner.
func ExecHeadRunner(ctx context.Context, repo, head, ref string) (int, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "merge-base", "--is-ancestor", head, ref)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		return ee.ExitCode(), nil
	default:
		return -1, err
	}
}

// headNegativeTTL is how long a "not landed" answer is reused: a fleet-host
// landing ff-updates the checkout, so a fresh head is retried soon.
const headNegativeTTL = time.Minute

// GitHeadKnown returns a ReceiptPolicy.HeadKnown that reports whether head is
// an ancestor of ref (normally origin/main) in the fleet-host checkout at
// repo. A landed commit stays landed, so a yes is cached for the process; a no
// is cached for headNegativeTTL; an error is never cached and refuses. Exit 1
// is "not an ancestor"; any other nonzero exit (unknown object, not a repo)
// is an error, so a head the checkout has never seen is refused with a reason.
func GitHeadKnown(repo, ref string, run HeadRunner, now func() time.Time) func(string) (bool, error) {
	var mu sync.Mutex
	yes := map[string]bool{}
	no := map[string]time.Time{}
	return func(head string) (bool, error) {
		mu.Lock()
		if yes[head] {
			mu.Unlock()
			return true, nil
		}
		if until, ok := no[head]; ok && now().Before(until) {
			mu.Unlock()
			return false, nil
		}
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rc, err := run(ctx, repo, head, ref)
		if err != nil {
			return false, err
		}
		mu.Lock()
		defer mu.Unlock()
		switch rc {
		case 0:
			yes[head] = true
			return true, nil
		case 1:
			no[head] = now().Add(headNegativeTTL)
			return false, nil
		default:
			return false, fmt.Errorf("git merge-base exit %d in %s (commit unknown to the checkout?)", rc, repo)
		}
	}
}
