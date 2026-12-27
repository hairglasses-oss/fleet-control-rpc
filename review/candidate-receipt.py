import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
CASE = "TestOfflineCandidateSelection"
PACKAGE = "github.com/hairglasses-oss/fleet-control-rpc/cmd/fcp"
PINS = {"cmd/fcp/autonext_plan_test.go": "ae34cba17a99040fea8f308b02b5962ac5044ebc",
        "cmd/fcp/testdata/candidate-review.json": "732a1851a1211dbdfe19eb9ce3cf5a3019911b69"}


def git(*args):
    return subprocess.run(["git", "--no-replace-objects", *args], cwd=ROOT, stdin=subprocess.DEVNULL,
                          env={"PATH": os.defpath, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1",
                               "GIT_ALLOW_PROTOCOL": "", "GIT_NO_LAZY_FETCH": "1", "GIT_OPTIONAL_LOCKS": "0"},
                          check=True, timeout=10, capture_output=True).stdout.strip()


def ready(revision):
    return (git("rev-parse", "--verify", "HEAD^{commit}").decode() == revision
            and not git("status", "--porcelain", "--untracked-files=all")
            and all(git("rev-parse", revision + ":" + path).decode() == oid for path, oid in PINS.items()))


def observe(revision, modules, cache):
    if not ready(revision) or any(not path.is_absolute() or not path.is_dir() for path in (modules, cache)):
        return "unknown"
    go = shutil.which("go")
    if not go:
        return "unknown"
    with tempfile.TemporaryDirectory() as scratch, tempfile.TemporaryFile() as output:
        env = {"PATH": os.defpath, "HOME": scratch, "LC_ALL": "C", "GOENV": "off", "GOTOOLCHAIN": "local",
               "GOWORK": "off", "GOPROXY": "off", "GOSUMDB": "off", "GOTELEMETRY": "off", "GOAUTH": "off",
               "GOCACHE": str(cache), "GOMODCACHE": str(modules)}
        command = ["unshare", "--user", "--map-root-user", "--net", "--", str(Path(go).resolve()),
                   "test", "-mod=readonly", "-json", "-count=1", "-run", "^" + CASE + "$", "./cmd/fcp"]
        proc = subprocess.run(command, cwd=ROOT, env=env, stdin=subprocess.DEVNULL, stdout=output,
                              stderr=subprocess.DEVNULL, timeout=180, check=False)
        if output.tell() > 262144 or not ready(revision):
            return "unknown"
        output.seek(0)
        events = [json.loads(line) for line in output]
    ends = {}
    for event in events:
        if event.get("Package") == PACKAGE and event.get("Action") in ("pass", "fail", "skip"):
            ends.setdefault(event.get("Test"), []).append(event["Action"])
    children = [name for name in ends if name and name.startswith(CASE + "/")]
    if len(children) != 22 or set(ends) != {None, CASE, *children}:
        return "unknown"
    if proc.returncode == 0 and all(actions == ["pass"] for actions in ends.values()):
        return "pass"
    failure = any(event.get("Test") in children and event.get("Action") == "output"
                  and "transport_calls=" in event.get("Output", "") for event in events)
    if (proc.returncode == 1 and ends[CASE] == ends[None] == ["fail"] and failure
            and all(ends[name] in (["pass"], ["fail"]) for name in children)):
        return "fail"
    return "unknown"


def main():
    if len(sys.argv) != 3:
        return 2
    try:
        revision = git("rev-parse", "--verify", "HEAD^{commit}").decode()
        if not re.fullmatch("[0-9a-f]{40}", revision):
            return 2
    except (OSError, ValueError, subprocess.SubprocessError):
        return 2
    try:
        status = observe(revision, Path(sys.argv[1]), Path(sys.argv[2]))
    except (OSError, ValueError, subprocess.SubprocessError):
        status = "unknown"
    row = {"name": "autonext-candidate", "revision": revision, "status": status,
           "observed_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
    print(json.dumps({"schema": "gatekit/v1", "checks": [row]}))
    return {"pass": 0, "fail": 1, "unknown": 2}[status]


if __name__ == "__main__":
    sys.exit(main())
