package prewarm

import (
	"errors"
	"strings"
	"testing"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

const gib = int64(1) << 30

func in(free int64, pressure float64, have map[string]bool) Input {
	cfg := config.Default()
	cfg.Prewarm.Images = []string{"docker.io/library/golang:1.24", "node:22", "postgres:16"}
	d := scan.Disk{Mount: "/", Size: 200 * gib, Free: free}
	hs := map[string]plan.Headroom{"/": {Keep: 20 * gib, Hysteresis: 5 * gib}}
	return Input{Cfg: cfg, Disks: []scan.Disk{d}, Headrooms: hs,
		Pressure: func() (float64, bool) { return pressure, true },
		Present: func(ref string) (bool, error) {
			if have == nil {
				return false, nil
			}
			return have[ref], nil
		}}
}

func TestNextPullsTheFirstMissingImageOnAnIdleHost(t *testing.T) {
	d := Next(in(30*gib, 1, map[string]bool{"docker.io/library/golang:1.24": true}))
	if d.Image != "node:22" {
		t.Fatalf("%+v: want the first missing image, one only", d)
	}
	if d := Next(in(30*gib, 1, map[string]bool{"docker.io/library/golang:1.24": true, "node:22": true, "postgres:16": true})); d.Image != "" || !strings.Contains(d.Why, "every configured image is present") {
		t.Fatalf("%+v", d)
	}
}

// The gate: never pull at or below headroom + hysteresis, never under I/O pressure.
func TestNextNeverPullsBelowHeadroomPlusHysteresisOrUnderPressure(t *testing.T) {
	for _, c := range []struct {
		name     string
		free     int64
		pressure float64
		want     string
	}{
		{"exactly headroom + margin is enough", 25 * gib, 1, ""},
		{"one byte under headroom + margin", 25*gib - 1, 1, "waits for"},
		{"below headroom", 19 * gib, 1, "waits for"},
		{"pressure at the limit", 100 * gib, 20, "io pressure"},
		{"pressure above the limit", 100 * gib, 55, "io pressure"},
		{"pressure just under the limit", 100 * gib, 19.9, ""},
	} {
		d := Next(in(c.free, c.pressure, nil))
		if c.want == "" && d.Image == "" || c.want != "" && (d.Image != "" || !strings.Contains(d.Why, c.want)) {
			t.Errorf("%s: %+v", c.name, d)
		}
	}
	// Every disk counts, not only the first.
	i := in(100*gib, 1, nil)
	i.Disks = append(i.Disks, scan.Disk{Mount: "/srv/ci/data", Free: 10 * gib})
	i.Headrooms["/srv/ci/data"] = plan.Headroom{Keep: 25 * gib, Hysteresis: 6 * gib}
	if d := Next(i); d.Image != "" || !strings.Contains(d.Why, "/srv/ci/data") {
		t.Errorf("second disk below its reserve: %+v", d)
	}
}

func TestNextWithNothingConfiguredOrDockerDown(t *testing.T) {
	i := in(100*gib, 1, nil)
	i.Cfg.Prewarm.Images = nil
	if d := Next(i); d.Image != "" {
		t.Errorf("%+v", d)
	}
	i = in(100*gib, 1, nil)
	i.Present = func(string) (bool, error) { return false, errors.New("socket gone") }
	if d := Next(i); d.Image != "" || !strings.Contains(d.Why, "socket gone") {
		t.Errorf("%+v", d)
	}
}

func TestQueryAndStreamError(t *testing.T) {
	for ref, want := range map[string]string{
		"golang:1.24":                  "fromImage=golang&tag=1.24",
		"golang":                       "fromImage=golang&tag=latest",
		"reg.example:5000/team/app:v1": "fromImage=reg.example%3A5000%2Fteam%2Fapp&tag=v1",
		"alpine@sha256:abc":            "fromImage=alpine%40sha256%3Aabc",
	} {
		if got := query(ref); got != want {
			t.Errorf("%s -> %s want %s", ref, got, want)
		}
	}
	ok := `{"status":"Pulling from library/golang"}` + "\n" + `{"status":"Status: Downloaded newer image"}` + "\n"
	if err := StreamError([]byte(ok)); err != nil {
		t.Error(err)
	}
	bad := `{"status":"Pulling from library/nope"}` + "\n" + `{"errorDetail":{"message":"pull access denied"},"error":"pull access denied for nope"}` + "\n"
	if err := StreamError([]byte(bad)); err == nil || !strings.Contains(err.Error(), "pull access denied") {
		t.Errorf("a failed pull is a 200 with an error message: %v", err)
	}
}

// A full mount that holds only a shared service is not where images go: it holds up nothing, the others still do.
func TestNextIgnoresServiceOnlyMounts(t *testing.T) {
	i := in(100*gib, 1, nil)
	i.Disks = append([]scan.Disk{{Mount: "/var/kvm/buildkit", Free: 11 * gib}}, i.Disks...)
	i.Headrooms["/var/kvm/buildkit"] = plan.Headroom{Keep: 13 * gib, Hysteresis: 5 * gib}
	if d := Next(i); d.Image != "" || !strings.Contains(d.Why, "/var/kvm/buildkit") {
		t.Fatalf("an ordinary mount must hold the pull up: %+v", d)
	}
	i.ServiceOnly = []string{"/var/kvm/buildkit"}
	if d := Next(i); d.Image == "" {
		t.Fatalf("%+v", d)
	}
	i.Disks[1].Free = 10 * gib
	if d := Next(i); d.Image != "" || !strings.Contains(d.Why, "/ has") {
		t.Fatalf("the ordinary disk still counts: %+v", d)
	}
}
