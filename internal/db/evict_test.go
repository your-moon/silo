package db

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func tplRow(name, project string, size int64, last time.Time) Row {
	return Row{Name: name, Size: size, IsTemplate: true, Meta: &Meta{Kind: "template", Project: project, Created: last, LastLease: last}}
}

func TestChooseEvictionsIdlestFirstWhenOverCount(t *testing.T) {
	now := newClock().Now()
	rows := []Row{
		tplRow("tpl_000000000001", "a", 1<<20, now.Add(-1*time.Hour)),
		tplRow("tpl_000000000002", "a", 1<<20, now.Add(-30*time.Hour)),
		tplRow("tpl_000000000003", "a", 1<<20, now.Add(-10*time.Hour)),
		tplRow("tpl_000000000004", "a", 1<<20, now.Add(-5*time.Hour)),
	}
	got := ChooseEvictions(EvictInput{Templates: rows, RAMCap: 1 << 30, RAMUsed: 4 << 20, MaxTemplates: 2, Now: now, Protect: DefaultProtect})
	want := []string{"tpl_000000000002", "tpl_000000000003"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestChooseEvictionsNothingWhenWithinLimits(t *testing.T) {
	now := newClock().Now()
	rows := []Row{tplRow("tpl_000000000001", "a", 1<<20, now.Add(-100*time.Hour))}
	if got := ChooseEvictions(EvictInput{Templates: rows, RAMCap: 1 << 30, RAMUsed: 1 << 20, MaxTemplates: 8, Now: now, Protect: DefaultProtect}); len(got) != 0 {
		t.Fatalf("an idle template within the limits must stay warm: %v", got)
	}
}

func TestChooseEvictionsRAMHighWaterDownToLowWater(t *testing.T) {
	now := newClock().Now()
	gib := int64(1 << 30)
	rows := []Row{
		tplRow("tpl_000000000001", "a", gib/4, now.Add(-1*time.Hour)),
		tplRow("tpl_000000000002", "a", gib/4, now.Add(-20*time.Hour)),
		tplRow("tpl_000000000003", "a", gib/4, now.Add(-10*time.Hour)),
	}
	// 0.95 of a 1 GiB engine used: above the high-water mark. Free down to 0.75: 0.2 GiB, so one template.
	used := int64(0.95 * float64(gib))
	got := ChooseEvictions(EvictInput{Templates: rows, RAMCap: gib, RAMUsed: used, MaxTemplates: 8, Now: now, Protect: DefaultProtect})
	if !reflect.DeepEqual(got, []string{"tpl_000000000002"}) {
		t.Fatalf("got %v", got)
	}
	// 0.85 is below the high-water mark: no eviction yet, so a full engine does not thrash
	if got := ChooseEvictions(EvictInput{Templates: rows, RAMCap: gib, RAMUsed: int64(0.85 * float64(gib)), MaxTemplates: 8, Now: now, Protect: DefaultProtect}); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestChooseEvictionsProtectsJustUsed(t *testing.T) {
	now := newClock().Now()
	rows := []Row{
		tplRow("tpl_000000000001", "a", 1<<20, now.Add(-10*time.Second)),
		tplRow("tpl_000000000002", "a", 1<<20, now.Add(-3*time.Hour)),
	}
	got := ChooseEvictions(EvictInput{Templates: rows, RAMCap: 1 << 30, RAMUsed: 2 << 20, MaxTemplates: 1, Now: now, Protect: DefaultProtect})
	if !reflect.DeepEqual(got, []string{"tpl_000000000002"}) {
		t.Fatalf("got %v", got)
	}
}

func TestExpiredLeasesOldestFirst(t *testing.T) {
	now := newClock().Now()
	mk := func(name string, exp time.Duration) Row {
		return Row{Name: name, Meta: &Meta{Kind: "lease", Expires: now.Add(exp)}}
	}
	got := ExpiredLeases([]Row{mk("lease_000000000001_0", -time.Minute), mk("lease_000000000001_1", time.Minute), mk("lease_000000000001_2", -time.Hour),
		tplRow("tpl_000000000001", "a", 1, now)}, now)
	if !reflect.DeepEqual(got, []string{"lease_000000000001_2", "lease_000000000001_0"}) {
		t.Fatalf("got %v", got)
	}
}

func TestChooseEvictionsProtectedTemplateStaysEvenWhenRAMIsShort(t *testing.T) {
	now := newClock().Now()
	gib := int64(1 << 30)
	rows := []Row{
		tplRow("tpl_000000000001", "a", gib/2, now.Add(-10*time.Second)), // just built: its job is about to lease it
		tplRow("tpl_000000000002", "a", gib/10, now.Add(-3*time.Hour)),
	}
	got := ChooseEvictions(EvictInput{Templates: rows, RAMCap: gib, RAMUsed: gib * 95 / 100, MaxTemplates: 8, Now: now, Protect: DefaultProtect})
	if !reflect.DeepEqual(got, []string{"tpl_000000000002"}) {
		t.Fatalf("got %v: the fresh template must stay even though the need is not met", got)
	}
}

func TestChooseEvictionsWithoutACountLimitGoesByRAMOnly(t *testing.T) {
	now := newClock().Now()
	gib := int64(1 << 30)
	var rows []Row
	for i := range 200 {
		rows = append(rows, tplRow(fmt.Sprintf("tpl_%012d", i), "a", 4<<20, now.Add(-time.Duration(i+1)*time.Hour)))
	}
	for _, max := range []int{0, -1} {
		in := EvictInput{Templates: rows, RAMCap: gib, RAMUsed: 800 << 20, MaxTemplates: max, Now: now, Protect: DefaultProtect}
		if got := ChooseEvictions(in); len(got) != 0 {
			t.Errorf("max %d: %d evicted with RAM to spare", max, len(got))
		}
		in.RAMUsed = gib * 95 / 100 // down to 75%: about 205 MiB, 52 templates of 4 MiB
		if got := ChooseEvictions(in); len(got) != 52 || got[0] != "tpl_000000000199" {
			t.Errorf("max %d: %d evicted, first %v", max, len(got), got[:min(1, len(got))])
		}
	}
}
