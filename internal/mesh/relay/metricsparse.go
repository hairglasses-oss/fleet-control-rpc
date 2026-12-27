package relay

import (
	"bufio"
	"io"
	"strconv"
	"strings"
)

// Sample is one sample line of a Prometheus text exposition (format 0.0.4).
type Sample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// ParseMetrics reads what WriteMetrics writes. It is tolerant, because the
// text comes from another host's relay, which may run a different build:
// comments, blank lines and lines it cannot read are skipped, never an error.
// The only error is a read failure.
func ParseMetrics(r io.Reader) ([]Sample, error) {
	var out []Sample
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if s, ok := parseSample(line); ok {
			out = append(out, s)
		}
	}
	return out, sc.Err()
}

func parseSample(line string) (Sample, bool) {
	end := strings.IndexAny(line, "{ \t")
	if end <= 0 {
		return Sample{}, false
	}
	s := Sample{Name: line[:end], Labels: map[string]string{}}
	rest := line[end:]
	if rest[0] == '{' {
		n, ok := parseSampleLabels(rest[1:], s.Labels)
		if !ok {
			return Sample{}, false
		}
		rest = rest[1+n:]
	}
	f := strings.Fields(rest) // value, then an optional timestamp
	if len(f) == 0 {
		return Sample{}, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return Sample{}, false
	}
	s.Value = v
	return s, true
}

// parseSampleLabels reads key="value" pairs from s, which starts just after
// '{'. It returns the number of bytes used, the closing '}' included.
func parseSampleLabels(s string, into map[string]string) (int, bool) {
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			return 0, false
		}
		if s[i] == '}' {
			return i + 1, true
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			return 0, false
		}
		key := strings.TrimSpace(s[i : i+eq])
		i += eq + 1
		if i >= len(s) || s[i] != '"' {
			return 0, false
		}
		end := i + 1
		for end < len(s) && s[end] != '"' {
			if s[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(s) {
			return 0, false
		}
		val, err := strconv.Unquote(s[i : end+1])
		if err != nil {
			val = s[i+1 : end]
		}
		into[key] = val
		i = end + 1
	}
}

// FindSample returns the first sample with that name whose labels include
// every pair in want.
func FindSample(samples []Sample, name string, want map[string]string) (Sample, bool) {
next:
	for _, s := range samples {
		if s.Name != name {
			continue
		}
		for k, v := range want {
			if s.Labels[k] != v {
				continue next
			}
		}
		return s, true
	}
	return Sample{}, false
}
