// Package conformance holds the Claude Code inbox-protocol shapes the relay was
// built against, one directory per measured Claude Code version,
// and the helpers the conformance tests and `fleet-mesh conformance` use to
// compare a frame or a registry row against them.
//
// Fixtures are redacted: socket pids, session ids, message ids, tokens, cwd and
// names are fixed placeholders. Only key names and value types are compared,
// never values. Sources are named in fixtures/README.md.
package conformance

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

//go:embed fixtures
var fixtures embed.FS

// Fixture file names. A version directory may hold any subset.
const (
	NativeFrame = "native-frame.jsonl" // optional auth line, then the user frame a native SendMessage writes
	StatusFrame = "status-frame.jsonl" // optional auth line, then a peer_message_status control frame
	RegistryRow = "registry-row.json"  // one ~/.claude/sessions/<pid>.json row
	VersionFile = "VERSION"
	SumsFile    = "SHA256SUMS"
)

// Versions returns the fixture versions, oldest first.
func Versions() []string {
	ents, err := fs.ReadDir(fixtures, "fixtures")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Slice(out, func(i, j int) bool { return CompareVersions(out[i], out[j]) < 0 })
	return out
}

// Latest returns the newest fixture version that holds name, or "".
func Latest(name string) string {
	vs := Versions()
	for i := len(vs) - 1; i >= 0; i-- {
		if _, err := Read(vs[i], name); err == nil {
			return vs[i]
		}
	}
	return ""
}

// Read returns one fixture file.
func Read(version, name string) ([]byte, error) {
	return fixtures.ReadFile(path.Join("fixtures", version, name))
}

// Files lists the files of one version directory, sorted.
func Files(version string) ([]string, error) {
	ents, err := fs.ReadDir(fixtures, path.Join("fixtures", version))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// Sums renders the SHA256SUMS body for a version directory (every file except
// SHA256SUMS itself), in `sha256sum` format.
func Sums(version string) (string, error) {
	names, err := Files(version)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, n := range names {
		if n == SumsFile {
			continue
		}
		data, err := Read(version, n)
		if err != nil {
			return "", err
		}
		h := sha256.Sum256(data)
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(h[:]), n)
	}
	return b.String(), nil
}

// Lines splits a .jsonl fixture into its non-empty lines.
func Lines(data []byte) [][]byte {
	var out [][]byte
	for _, l := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(l)) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// FrameOfType returns the first line of a .jsonl fixture whose top-level
// "type" is typ.
func FrameOfType(data []byte, typ string) ([]byte, bool) {
	for _, l := range Lines(data) {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(l, &head) == nil && head.Type == typ {
			return l, true
		}
	}
	return nil, false
}

// Shape flattens a JSON object into key path -> JSON type name ("string",
// "number", "bool", "null", "array", "object"). Nested objects add dotted keys
// ("message.role") as well as their own "object" entry. Array elements are not
// descended into.
func Shape(raw []byte) (map[string]string, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("not a JSON object")
	}
	out := map[string]string{}
	flatten("", obj, out)
	return out, nil
}

func flatten(prefix string, obj map[string]any, out map[string]string) {
	for k, v := range obj {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		out[key] = TypeName(v)
		if m, ok := v.(map[string]any); ok {
			flatten(key, m, out)
		}
	}
}

// TypeName names the JSON type of a decoded value.
func TypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "bool"
	case json.Number, float64, int, int64:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// Diff compares two shapes. missing: keys in want only; added: keys in got
// only; changed: "key: want T, got U". Each list is sorted.
func Diff(want, got map[string]string) (missing, added, changed []string) {
	for k, t := range want {
		g, ok := got[k]
		switch {
		case !ok:
			missing = append(missing, k)
		case g != t:
			changed = append(changed, fmt.Sprintf("%s: want %s, got %s", k, t, g))
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			added = append(added, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(added)
	sort.Strings(changed)
	return
}

// CompareVersions orders dotted numeric versions ("2.1.317" < "2.1.322");
// a non-numeric part compares as text.
func CompareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y string
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		xi, ex := strconv.Atoi(x)
		yi, ey := strconv.Atoi(y)
		switch {
		case ex == nil && ey == nil && xi != yi:
			if xi < yi {
				return -1
			}
			return 1
		case (ex != nil || ey != nil) && x != y:
			return strings.Compare(x, y)
		}
	}
	return 0
}
