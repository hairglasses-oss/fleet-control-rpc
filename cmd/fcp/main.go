// fcp is the single-window view of the fleet controller and its steering
// verbs. It calls the controller routes that already exist and nothing else
// . Standard library only.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // America/Los_Angeles must resolve on a host without zoneinfo
)

// Exit codes. 2 means UNKNOWN: the answer could not be read, never "ok".
const (
	exitOK      = 0
	exitHTTP    = 1
	exitUnknown = 2
	exitUsage   = 64
)

const (
	defaultURL     = "http://192.0.2.10:8080"
	envURL         = "FLEET_CONTROLLER_URL"
	envAutonextDir = "FCP_AUTONEXT_DIR"
	defaultTimeout = 15 * time.Second
)

// exitErr is a command failure: msg goes to stderr, code is the exit status.
type exitErr struct {
	code int
	msg  string
}

func (e *exitErr) Error() string { return e.msg }

func usageErr(format string, a ...any) *exitErr {
	return &exitErr{code: exitUsage, msg: "fcp: " + fmt.Sprintf(format, a...)}
}

// timeoutValue is a flag.Value that takes "15s", "2m" or a bare number of seconds.
type timeoutValue struct{ d *time.Duration }

func (t timeoutValue) String() string {
	if t.d == nil {
		return ""
	}
	return t.d.String()
}

func (t timeoutValue) Set(s string) error {
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		if n <= 0 {
			return errors.New("timeout must be above 0")
		}
		*t.d = time.Duration(n * float64(time.Second))
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return errors.New("want a duration such as 15s, or a number of seconds")
	}
	*t.d = d
	return nil
}

// cli is one invocation: global settings plus the output streams. now and hc
// are injected by tests.
type cli struct {
	url             string
	timeout         time.Duration
	json            bool
	grpc            bool
	cfAccessFromEnv bool
	autonextDir     string
	stdout          io.Writer
	stderr          io.Writer
	getenv          func(string) string
	now             func() time.Time
	hc              *http.Client
}

func (c *cli) globalFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.url, "url", c.url, "controller URL (env "+envURL+")")
	fs.Var(timeoutValue{&c.timeout}, "timeout", "request timeout (default 15s)")
	fs.StringVar(&c.autonextDir, "autonext-dir", c.autonextDir, "host-local auto-next directory (env "+envAutonextDir+")")
	fs.BoolVar(&c.json, "json", c.json, "print the controller's raw JSON body instead of a table")
	fs.BoolVar(&c.grpc, "grpc", c.grpc, "use gRPC (h2c on http://, HTTP/2 on https://) for FleetService verbs")
	fs.BoolVar(&c.cfAccessFromEnv, "cf-access-from-env", c.cfAccessFromEnv, "require CF_ACCESS_CLIENT_ID and CF_ACCESS_CLIENT_SECRET from env")
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("fcp "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseArgs parses flags interleaved with positional arguments. Everything after
// the first "--" is returned as tail (the flag package would swallow the marker).
func parseArgs(fs *flag.FlagSet, args []string) (pos, tail []string, hasTail bool, err error) {
	for i, a := range args {
		if a == "--" {
			tail, hasTail, args = args[i+1:], true, args[:i]
			break
		}
	}
	for {
		if err = fs.Parse(args); err != nil {
			return nil, nil, false, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, tail, hasTail, nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

const usageText = `usage: fcp [--url URL] [--timeout 15s] [--json] [--grpc] [--cf-access-from-env] [VERB] [ARGS]

  fleet                          hosts, counts, halt and advise pick (default)
  healthz                        controller liveness check (--grpc supported)
  hosts                          list hosts (--grpc supported)
  sessions [--host H]            every session the host relays reported
  advise [--provider P] [...]    which host is quiet right now
  resolve NAME                   which fleet host is this name
  drain HOST [--reason R]        stop new placements on HOST
  undrain HOST                   return a draining host to active
  placements [--state S]         list placements (--grpc supported)
  placement ID                   one placement (--grpc supported)
  stop ID [--grace-s N] [--reason R]   stop a placement
  cancel ID                      cancel a QUEUED placement
  run --kind job|agent --classes k=v,... [--holder H] [--max-wait-s N] [--dry-run] -- CMD... (--grpc supported)
  halt [--ttl-s N --reason R | --clear]   read, raise or clear the fleet HALT
  walls                          Codex threads stopped at a usage wall (the takeover list)
  autonext [--all]               host-LOCAL auto-next state files
  autonext-plan review-candidate ID AS_OF FIXTURE_JSON   select an action in an offline fixture

Mutating verbs take --dry-run-local: print the request and send nothing.
Controller URL: --url, else $` + envURL + `, else ` + defaultURL + `.
Exit: 0 ok, 1 controller 4xx/5xx, 2 transport error or unreadable body (UNKNOWN), 64 usage.
`

func run(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	return runAt(args, stdout, stderr, getenv, time.Now, &http.Client{})
}

func runAt(args []string, stdout, stderr io.Writer, getenv func(string) string, now func() time.Time, hc *http.Client) int {
	c := &cli{url: defaultURL, timeout: defaultTimeout, stdout: stdout, stderr: stderr, getenv: getenv, now: now, hc: hc}
	if v := strings.TrimSpace(getenv(envURL)); v != "" {
		c.url = v
	}
	gfs := newFlagSet("", stderr)
	gfs.Usage = func() {}
	c.globalFlags(gfs)
	if err := gfs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stdout, usageText)
			return exitOK
		}
		_, _ = fmt.Fprint(stderr, usageText)
		return exitUsage
	}
	rest := gfs.Args()
	verb := "fleet"
	if len(rest) > 0 {
		verb, rest = rest[0], rest[1:]
	}
	if verb == "help" {
		_, _ = fmt.Fprint(stdout, usageText)
		return exitOK
	}
	cmds := map[string]func(*cli, []string) error{
		"fleet": cmdFleet, "healthz": cmdHealthz, "hosts": cmdHosts, "sessions": cmdSessions, "advise": cmdAdvise, "resolve": cmdResolve,
		"drain": cmdDrain, "undrain": cmdUndrain, "placements": cmdPlacements, "placement": cmdPlacement,
		"stop": cmdStop, "cancel": cmdCancel, "run": cmdRun, "halt": cmdHalt, "autonext": cmdAutonext,
		"walls": cmdWalls, "autonext-plan": cmdAutonextPlan,
	}
	fn, ok := cmds[verb]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "fcp: unknown verb %q\n", verb)
		_, _ = fmt.Fprint(stderr, usageText)
		return exitUsage
	}
	if c.grpc && !grpcVerbs[verb] {
		_, _ = fmt.Fprintf(stderr, "fcp: --grpc is not supported for verb %q (supported: healthz, hosts, placements, placement, run)\n", verb)
		return exitUsage
	}
	err := fn(c, rest)
	if err == nil {
		return exitOK
	}
	var ee *exitErr
	if errors.As(err, &ee) {
		if ee.msg != "" {
			_, _ = fmt.Fprintln(stderr, ee.msg)
		}
		return ee.code
	}
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	// A flag parse error: the flag package already printed it.
	return exitUsage
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.Getenv))
}
