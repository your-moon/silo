package units

import (
	"fmt"
	"strconv"
	"strings"
)

var suffix = []struct {
	s string
	m float64
}{
	{"tib", 1 << 40}, {"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10},
	{"tb", 1e12}, {"gb", 1e9}, {"mb", 1e6}, {"kb", 1e3}, {"b", 1},
}

// Parse reads sizes as printed by the docker CLI ("558.7MB", "8.192kB", "0B").
// Docker uses decimal units, so "MB" is 1e6; "MiB" is binary.
func Parse(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" || t == "n/a" {
		return 0, fmt.Errorf("no size in %q", s)
	}
	for _, u := range suffix {
		if strings.HasSuffix(t, u.s) {
			f, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(t, u.s)), 64)
			if err != nil {
				return 0, fmt.Errorf("bad size %q", s)
			}
			return int64(f*u.m + 0.5), nil
		}
	}
	return 0, fmt.Errorf("bad size %q", s)
}

// Human formats bytes with binary units, for output only.
func Human(n int64) string {
	neg := ""
	if n < 0 {
		neg, n = "-", -n
	}
	const k = 1024.0
	f := float64(n)
	for _, u := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
		if f < k || u == "TiB" {
			if u == "B" {
				return fmt.Sprintf("%s%d B", neg, n)
			}
			return fmt.Sprintf("%s%.1f %s", neg, f, u)
		}
		f /= k
	}
	return ""
}

func Signed(n int64) string {
	if n > 0 {
		return "+" + Human(n)
	}
	return Human(n)
}
