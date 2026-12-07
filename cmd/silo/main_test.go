package main

import (
	"strings"
	"testing"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/topo"
)

const gib = int64(1 << 30)

// The apply log line names the guest term, and a disk that is fine alone is BELOW once its guest may grow.
func TestHeadroomLineCountsTheGuestsGrowth(t *testing.T) {
	cfg := config.Default()
	disks := []scan.Disk{{Mount: "/srv/ci/data", Size: 234 * gib, Used: 190 * gib, Free: 44 * gib}}
	line, need := headroomLine(cfg, disks, 0, nil)
	if need || !strings.Contains(line, "(burst 0 B) ok") {
		t.Fatalf("%v %s", need, line)
	}
	g := map[string]topo.GrowthInfo{"/srv/ci/data": {Bytes: 34 * gib, Note: "guest ci-2 may still grow 34.0 GiB"}}
	if _, need := headroomLine(cfg, disks, 0, g); need {
		t.Fatal("by default the guests' growth is an alert, not a reserve")
	}
	on := true
	cfg.GuestHeadroom = &on
	line, need = headroomLine(cfg, disks, 0, g)
	if !need || !strings.Contains(line, "keeps >= 45.7 GiB (own 11.7 GiB + guest ci-2 may still grow 34.0 GiB) BELOW") {
		t.Fatalf("%v %s", need, line)
	}
	off := false
	cfg.GuestHeadroom = &off
	if _, need := headroomLine(cfg, disks, 0, g); need {
		t.Fatal("guest_headroom: false must ignore the guests")
	}
}
