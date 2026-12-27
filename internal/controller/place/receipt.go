package place

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// DefaultReceiptDir is where fleet-host-verify --receipt writes
// <host>/latest.json.
const DefaultReceiptDir = "/var/lib/fleet-state/fleet-host/verify"

// receiptSchema is the only receipt schema this reader accepts; a changed
// format is a new schema string and an explicit decision to read it.
const receiptSchema = "fleet-host-verify/v1"

// hidPattern is the only shape of host id ReadReceipt will join into a path.
var hidPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Receipt is the controller's reading of one host's verify receipt. OK is true
// only for a PASS receipt whose digest recomputes, whose host matches and
// whose verified_at is within model.ReceiptMaxAge; otherwise Reason says why.
// The other fields carry whatever was readable before the first failure.
type Receipt struct {
	Host       string
	VerifiedAt time.Time
	Verdict    string
	Exit       int
	Digest     string
	OK         bool
	Reason     string
	Path       string
	// Waiver is set when OK came from ReceiptPolicy.AdmitS6Only rather than
	// a PASS verdict; Waived lists the boot-chain row ids it admitted.
	Waiver string
	Waived []string
}

// ReadReceipt reads dir/hid/latest.json and judges it at now. Checks run in
// order: readable, JSON object, schema, host, digest, verdict/exit,
// verified_at, age, provenance. The digest is checked before the verdict so a MISMATCH
// receipt that is intact is reported as a MISMATCH, and a tampered one as a
// digest failure.
func ReadReceipt(dir, hid string, now time.Time) Receipt {
	return ReadReceiptPolicy(dir, hid, now, ReceiptPolicy{})
}

// ReadReceiptPolicy is ReadReceipt under pol. Only the verdict check widens:
// readability, schema, host, digest and age apply to a waived receipt exactly
// as to a PASS one, and a waived receipt carries Waiver and Waived.
func ReadReceiptPolicy(dir, hid string, now time.Time, pol ReceiptPolicy) Receipt {
	// hid becomes a path component, so it is validated before the join: a
	// value such as "../x" or "" must never reach the filesystem.
	if !hidPattern.MatchString(hid) {
		return Receipt{OK: false, Reason: "receipt hid invalid"}
	}
	rc := Receipt{Path: filepath.Join(dir, hid, "latest.json")}
	fail := func(format string, a ...any) Receipt {
		rc.OK = false
		rc.Reason = fmt.Sprintf(format, a...)
		return rc
	}
	raw, err := os.ReadFile(rc.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail("receipt missing")
		}
		return fail("receipt unreadable: %v", err)
	}
	obj, err := decodeObject(raw)
	if err != nil {
		return fail("receipt unreadable: %v", err)
	}
	str := func(k string) (string, error) {
		v, ok := obj[k].(string)
		if !ok {
			return "", fmt.Errorf("field %s is not a string", k)
		}
		return v, nil
	}
	schema, err := str("schema")
	if err != nil {
		return fail("receipt unreadable: %v", err)
	}
	host, err := str("host")
	if err != nil {
		return fail("receipt unreadable: %v", err)
	}
	verdict, err := str("verdict")
	if err != nil {
		return fail("receipt unreadable: %v", err)
	}
	verifiedAt, err := str("verified_at")
	if err != nil {
		return fail("receipt unreadable: %v", err)
	}
	rc.Host, rc.Verdict = host, verdict
	rc.Digest, _ = obj["digest"].(string)
	exitNum, ok := obj["exit"].(json.Number)
	if !ok {
		return fail("receipt unreadable: field exit is not a number")
	}
	exit, err := strconv.Atoi(exitNum.String())
	if err != nil {
		return fail("receipt unreadable: field exit is not an integer")
	}
	rc.Exit = exit

	if schema != receiptSchema {
		return fail("receipt schema %s", schema)
	}
	if host != hid {
		return fail("receipt host %s != %s", host, hid)
	}
	if _, ok := checkDigest(obj); !ok {
		return fail("receipt digest mismatch")
	}
	var waived []string
	if verdict == "PASS" && exit == 0 {
		if why := passContradiction(obj); why != "" {
			return fail("receipt verdict PASS contradicts its rows: %s", why)
		}
	}
	if verdict != "PASS" || exit != 0 {
		if !pol.AdmitS6Only || verdict != "MISMATCH" || exit != 1 {
			return fail("receipt verdict %s exit %d", verdict, exit)
		}
		var outside []string
		waived, outside, err = bootChainOnly(obj)
		if err != nil {
			return fail("receipt verdict %s exit %d; s6 waiver refused: %v%s", verdict, exit, err, countsNote(obj))
		}
		if len(outside) > 0 {
			return fail("receipt verdict %s exit %d; %d mismatch rows outside S6/T6: %s", verdict, exit, len(outside), idList(outside, 3))
		}
	}
	t, err := time.Parse(time.RFC3339, verifiedAt)
	if err != nil {
		return fail("receipt unreadable: verified_at: %v", err)
	}
	rc.VerifiedAt = t
	if t.After(now) {
		return fail("receipt verified_at is in the future")
	}
	if age := now.Sub(t); age > model.ReceiptMaxAge {
		return fail("receipt stale %s", ageString(age))
	}
	// Provenance is judged last so a receipt that fails an earlier check keeps
	// that reason (MISMATCH, stale, digest); it only ever refuses.
	if why := checkProvenance(obj, pol); why != "" {
		return fail("receipt provenance: %s", why)
	}
	if waived != nil {
		rc.Waived = waived
		rc.Waiver = fmt.Sprintf("S6 boot-chain waiver: %d rows", len(waived))
	}
	rc.OK = true
	return rc
}

// decodeObject parses one JSON object, keeping numbers as json.Number so
// integers round-trip exactly, and rejects duplicate keys and trailing data.
func decodeObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeUniqueValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON object")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return obj, nil
}

// decodeUniqueValue preserves every JSON value while refusing ambiguous object
// members, including inside arrays. A digest over last-key-wins JSON cannot
// establish which of two conflicting fields the producer meant to attest.
func decodeUniqueValue(dec *json.Decoder, depth int) (any, error) {
	if depth > 10000 { // encoding/json's nesting limit, also for this token reader.
		return nil, errors.New("JSON nesting too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, container := tok.(json.Delim)
	if !container {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name, ok := key.(string)
			if !ok {
				return nil, errors.New("JSON object key is not a string")
			}
			if _, exists := obj[name]; exists {
				return nil, errors.New("duplicate JSON key")
			}
			value, err := decodeUniqueValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[name] = value
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return obj, nil
	case '[':
		array := make([]any, 0)
		for dec.More() {
			value, err := decodeUniqueValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return array, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}

// checkDigest recomputes "sha256:"+hex(sha256(canonical(obj without digest)))
// and reports that value and whether it equals obj["digest"]. A missing or
// non-string digest, or a value the canonicalizer cannot serialise, is false.
func checkDigest(obj map[string]any) (string, bool) {
	rest := make(map[string]any, len(obj))
	for k, v := range obj {
		if k != "digest" {
			rest[k] = v
		}
	}
	var buf bytes.Buffer
	if err := canonical(&buf, rest); err != nil {
		return "", false
	}
	sum := sha256.Sum256(buf.Bytes())
	got := "sha256:" + hex.EncodeToString(sum[:])
	want, ok := obj["digest"].(string)
	return got, ok && want == got
}

// canonical writes v with the semantics of Python
// json.dumps(v, sort_keys=True, separators=(",", ":"), ensure_ascii=False):
// object keys sorted bytewise, no whitespace, minimal string escaping, "/" and
// non-ASCII emitted raw, integers as integers, floats as Python repr.
func canonical(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writeString(buf, x)
	case json.Number:
		s, err := canonicalNumber(x.String())
		if err != nil {
			return err
		}
		buf.WriteString(s)
	case int:
		buf.WriteString(strconv.Itoa(x))
	case int64:
		buf.WriteString(strconv.FormatInt(x, 10))
	case float64:
		s, err := pyFloat(x)
		if err != nil {
			return err
		}
		buf.WriteString(s)
	case []any:
		buf.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := canonical(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeString(buf, k)
			buf.WriteByte(':')
			if err := canonical(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("canonical: unsupported type %T", v)
	}
	return nil
}

// writeString escapes like Python json.dumps(ensure_ascii=False): only '"',
// '\\' and control characters below 0x20 are escaped.
func writeString(buf *bytes.Buffer, s string) {
	const hexdigits = "0123456789abcdef"
	buf.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			buf.WriteString(`\"`)
		case c == '\\':
			buf.WriteString(`\\`)
		case c == '\n':
			buf.WriteString(`\n`)
		case c == '\r':
			buf.WriteString(`\r`)
		case c == '\t':
			buf.WriteString(`\t`)
		case c == '\b':
			buf.WriteString(`\b`)
		case c == '\f':
			buf.WriteString(`\f`)
		case c < 0x20:
			buf.WriteString(`\u00`)
			buf.WriteByte(hexdigits[c>>4])
			buf.WriteByte(hexdigits[c&0xf])
		default:
			buf.WriteByte(c)
		}
	}
	buf.WriteByte('"')
}

// canonicalNumber re-serialises a JSON number literal the way Python would
// after json.loads: a literal without fraction or exponent is an integer and
// is kept exactly (so a big integer round-trips); anything else is a float
// printed with repr.
func canonicalNumber(lit string) (string, error) {
	if !strings.ContainsAny(lit, ".eE") {
		if lit == "-0" {
			return "0", nil
		}
		return lit, nil
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		return "", fmt.Errorf("canonical: number %q: %w", lit, err)
	}
	return pyFloat(f)
}

// pyFloat formats f like Python's repr(float): shortest round-trip digits,
// fixed notation for decimal exponents in [-4, 16), otherwise d[.ddd]e+XX.
func pyFloat(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", errors.New("canonical: non-finite float")
	}
	sign := ""
	if math.Signbit(f) {
		sign = "-"
		f = -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde+XX
	mant, expStr, _ := strings.Cut(e, "e")
	digits := strings.Replace(mant, ".", "", 1)
	exp, err := strconv.Atoi(expStr)
	if err != nil {
		return "", err
	}
	decpt := exp + 1
	if decpt > 16 || decpt < -3 {
		var b strings.Builder
		b.WriteString(sign)
		b.WriteByte(digits[0])
		if len(digits) > 1 {
			b.WriteByte('.')
			b.WriteString(digits[1:])
		}
		b.WriteByte('e')
		x := decpt - 1
		if x < 0 {
			b.WriteByte('-')
			x = -x
		} else {
			b.WriteByte('+')
		}
		if x < 10 {
			b.WriteByte('0')
		}
		b.WriteString(strconv.Itoa(x))
		return b.String(), nil
	}
	switch {
	case decpt <= 0:
		return sign + "0." + strings.Repeat("0", -decpt) + digits, nil
	case decpt >= len(digits):
		return sign + digits + strings.Repeat("0", decpt-len(digits)) + ".0", nil
	default:
		return sign + digits[:decpt] + "." + digits[decpt:], nil
	}
}
