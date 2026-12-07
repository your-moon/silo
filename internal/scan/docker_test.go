package scan

import (
	"os"
	"strings"
	"testing"
	"time"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func count(items []Item, kind string, pred func(Item) bool) int {
	n := 0
	for _, it := range items {
		if it.Kind == kind && (pred == nil || pred(it)) {
			n++
		}
	}
	return n
}

func TestParseSystemDFFixture(t *testing.T) {
	items, err := ParseSystemDF(read(t, "sysdf.ci-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	for kind, min := range map[string]int{KindImage: 8, KindVolume: 8, KindBuildCache: 8} {
		if n := count(items, kind, nil); n < min {
			t.Errorf("%s items = %d, want at least %d", kind, n, min)
		}
	}
	if n := count(items, KindVolume, func(i Item) bool { return i.Dangling }); n == 0 {
		t.Error("fixture has volumes nobody mounts; none came out dangling")
	}
	if n := count(items, KindVolume, func(i Item) bool { return i.InUse }); n == 0 {
		t.Error("fixture has a mounted volume; none came out in use")
	}
	byID := map[string]Item{}
	for _, it := range items {
		byID[it.ID] = it
	}
	v := byID["volume:shop_dev_db_data"]
	if v.Size < 5_600_000_000 || v.Size > 5_700_000_000 || !v.InUse || v.Dangling {
		t.Errorf("db volume = %+v", v)
	}
	var img Item
	for id, it := range byID {
		if strings.HasPrefix(id, "image:registry.example.com/acme/api:dev-1f2e3d4c@") {
			img = it
		}
	}
	if !img.InUse || img.Stopped {
		t.Errorf("running api image should be in use and not stopped: %+v", img)
	}
	if img.Size <= 0 || !img.Approx {
		t.Errorf("image size/created: %+v", img)
	}
	cache := byID["buildcache:k1ogzij5fl1avvzdk9w6ndyx8"]
	if cache.Size < 45_000_000 || cache.Size > 46_000_000 || cache.UsageCount != 1 || cache.Dangling || cache.LastUsed.IsZero() {
		t.Errorf("build cache record = %+v", cache)
	}
	if n := count(items, KindBuildCache, func(i Item) bool { return i.Dangling }); n == 0 {
		t.Error("a record with usage count 0 must be dangling")
	}
}

func TestRunnerCacheVolumeOwnerFromLabel(t *testing.T) {
	items, _ := ParseSystemDF(read(t, "sysdf.ci-1.json"))
	found := false
	for _, it := range items {
		if it.Kind == KindVolume && strings.HasPrefix(it.Name, "runner-") && it.Labels != "" {
			found = true
			assignOwner(nil2(), &it)
			if !strings.HasPrefix(it.Owner, "project-") {
				t.Fatalf("%s owner = %q", it.Name, it.Owner)
			}
			break
		}
	}
	if !found {
		t.Fatal("no runner volume with project label in fixture")
	}
}

func TestParseBuildxDUFixture(t *testing.T) {
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	items := ParseBuildxDU(read(t, "buildx.ci-1.txt"), "default", now)
	if len(items) < 8 {
		t.Fatalf("records = %d, want the fixture's records", len(items))
	}
	first := items[0]
	if first.Size < 45_000_000 || first.Size > 46_000_000 || first.UsageCount != 1 || !first.Shared || first.Builder != "default" {
		t.Errorf("first = %+v", first)
	}
	if d := now.Sub(first.LastUsed); d < 11*24*time.Hour || d > 13*24*time.Hour {
		t.Errorf("last used age = %v, want about 12 days", d)
	}
	for _, it := range items {
		if it.UsageCount == 0 && !it.Dangling {
			t.Errorf("%s: never reused, must be dangling", it.ID)
		}
		if it.Ref == "" || it.Size <= 0 {
			t.Errorf("incomplete record %+v", it)
		}
	}
}

func TestParseAgo(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{"3 hours ago": 3 * time.Hour, "About an hour ago": time.Hour, "2 weeks ago": 14 * 24 * time.Hour} {
		if got := now.Sub(parseAgo(in, now)); got != want {
			t.Errorf("%q = %v want %v", in, got, want)
		}
	}
	if !parseAgo("never", now).IsZero() {
		t.Error("unparseable must be zero")
	}
}

func apiItems(t *testing.T, now time.Time) map[string]Item {
	t.Helper()
	items, err := ParseAPI(read(t, "apidf.ci-1.json"), read(t, "apips.ci-1.json"), now)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]Item{}
	for _, it := range items {
		m[it.ID] = it
	}
	if len(m) != len(items) {
		t.Fatal("duplicate item ids")
	}
	return m
}

func TestParseAPIExactBytesFromFixture(t *testing.T) {
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	m := apiItems(t, now)
	var img, vol, bc, dangling, unusedVol, shared int
	for _, it := range m {
		switch it.Kind {
		case KindImage:
			img++
			if it.Dangling {
				dangling++
			}
		case KindVolume:
			vol++
			if it.Dangling {
				unusedVol++
			}
		case KindBuildCache:
			bc++
			if it.Shared {
				shared++
			}
		}
		if it.Approx {
			t.Errorf("%s: API sizes are exact, not approximate", it.ID)
		}
	}
	if img < 8 || vol < 8 || bc < 8 || dangling == 0 || unusedVol == 0 || shared == 0 {
		t.Errorf("img=%d vol=%d bc=%d dangling=%d unusedVol=%d shared=%d", img, vol, bc, dangling, unusedVol, shared)
	}
	if v := m["volume:shop_dev_db_data"]; v.Size != 5662729987 || !v.InUse || v.LastUsedSrc != "running" || !v.LastUsed.Equal(now) {
		t.Errorf("db volume = %+v", v)
	}
	if v := m["volume:shop_old_data"]; !v.InUse || !v.Stopped || v.LastUsedSrc != "container" {
		t.Errorf("a volume only a stopped container mounts is in use but stopped: %+v", v)
	}
	b := m["buildcache:k1ogzij5fl1avvzdk9w6ndyx8"]
	if b.Size != 45854720 || !b.Shared || b.UsageCount != 1 || b.LastUsedSrc != "buildkit" ||
		!b.LastUsed.Equal(time.Date(2026, 1, 3, 4, 35, 38, 837422381, time.UTC)) {
		t.Errorf("build cache = %+v", b)
	}
}

func TestParseAPIUnusedItemsHaveNoLastUsed(t *testing.T) {
	m := apiItems(t, time.Now())
	n := 0
	for _, it := range m {
		if it.Kind == KindVolume && it.Dangling && it.LastUsedSrc == "" {
			n++
			if !it.LastUsed.IsZero() {
				t.Fatalf("%s: last used must not come from the creation date", it.Name)
			}
		}
	}
	if n == 0 {
		t.Fatal("expected unused volumes with no evidence")
	}
}

func TestParseAPIRunnerVolumeProjectFromLabel(t *testing.T) {
	m := apiItems(t, time.Now())
	for _, it := range m {
		if strings.HasPrefix(it.Name, "runner-0a1b2c3d4e5f60718293a4b5c6d7e8f9-cache") {
			assignOwner(nil2(), &it)
			if it.Owner != "project-101" {
				t.Errorf("owner = %q (label says project 101)", it.Owner)
			}
			return
		}
	}
	t.Fatal("volume missing")
}

func TestLabelBeatsNameForProjectID(t *testing.T) {
	it := Item{Kind: KindVolume, Name: "runner-t-project-5-concurrent-0-cache-x", Labels: "project.id=9"}
	assignOwner(nil2(), &it)
	if it.Owner != "project-9" {
		t.Errorf("owner = %q, want the label's project", it.Owner)
	}
}

func TestApplyHistoryNeverUsesCreationAndFloorsAtFirstSeen(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := t0.Add(5 * 24 * time.Hour)
	h1 := &Snapshot{Time: t0, Items: []Item{{ID: "v:a", InUse: true}, {ID: "v:b"}, {ID: "v:c", LastUsed: t0.Add(-time.Hour), LastUsedSrc: "container"}}}
	h2 := &Snapshot{Time: t0.Add(24 * time.Hour), Items: []Item{{ID: "v:a"}, {ID: "v:b"}}}
	items := []Item{{ID: "v:a"}, {ID: "v:b"}, {ID: "v:c"}, {ID: "v:new"}, {ID: "v:run", InUse: true}, {ID: "dir:x"}}
	ApplyHistory(items, []*Snapshot{h1, h2}, now)
	want := map[string]struct {
		t   time.Time
		src string
	}{
		"v:a": {t0, "history"}, "v:b": {t0, "first-seen"}, "v:c": {t0.Add(-time.Hour), "history"},
		"v:new": {time.Time{}, ""}, "v:run": {now, "running"}, "dir:x": {time.Time{}, ""},
	}
	for _, it := range items {
		w := want[it.ID]
		if !it.LastUsed.Equal(w.t) || it.LastUsedSrc != w.src {
			t.Errorf("%s = %v %q, want %v %q", it.ID, it.LastUsed, it.LastUsedSrc, w.t, w.src)
		}
	}
}

func TestInheritFromChildren(t *testing.T) {
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	items := []Item{
		{Kind: KindImage, ImageID: "base", LastUsed: old},
		{Kind: KindImage, ImageID: "mid", ParentID: "base", LastUsed: old},
		{Kind: KindImage, ImageID: "app", ParentID: "mid", LastUsed: recent},
		{Kind: KindImage, ImageID: "other", LastUsed: old},
	}
	InheritFromChildren(items)
	if !items[0].LastUsed.Equal(recent) || !items[1].LastUsed.Equal(recent) || !items[3].LastUsed.Equal(old) {
		t.Errorf("%v %v %v", items[0].LastUsed, items[1].LastUsed, items[3].LastUsed)
	}
}
