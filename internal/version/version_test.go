package version

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	bi := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	for _, c := range []struct {
		name, stamped string
		bi            *debug.BuildInfo
		ok            bool
		want          string
	}{
		{"go install", "dev", bi("v1.4.2"), true, "v1.4.2"},
		{"pseudo-version", "dev", bi("v0.0.0-20261207120000-abcdef123456"), true, "v0.0.0-20261207120000-abcdef123456"},
		{"local go build", "dev", bi("(devel)"), true, "dev"},
		{"no build info", "dev", nil, false, "dev"},
		{"empty module version", "dev", bi(""), true, "dev"},
		{"stamped build wins", "0997667", bi("v1.4.2"), true, "0997667"},
	} {
		if got := resolve(c.stamped, c.bi, c.ok); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
