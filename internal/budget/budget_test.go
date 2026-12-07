package budget

import (
	"testing"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

func budgets() []config.Budget {
	return []config.Budget{{Owner: "team-b", Bytes: 30 << 30, Enforce: true}, {Owner: "*", Bytes: 15 << 30, Enforce: true}}
}

func TestOverBudgetBoundary(t *testing.T) {
	for _, c := range []struct {
		owner string
		total int64
		over  int64
	}{
		{"team-b", 30 << 30, 0},
		{"team-b", 30<<30 + 1, 1},
		{"team-b", 29 << 30, 0},
		{"team-b", 31 << 30, 1 << 30},
		{"team-c", 15 << 30, 0},
		{"team-c", 16 << 30, 1 << 30},
	} {
		st := Check(map[string]int64{c.owner: c.total}, budgets())
		if len(st) != 1 || st[0].Over != c.over {
			t.Errorf("%s %d: %+v want over %d", c.owner, c.total, st, c.over)
		}
	}
}

func TestOwnLineBeatsDefault(t *testing.T) {
	st := Check(map[string]int64{"team-b": 20 << 30, "team-c": 20 << 30}, budgets())
	over := OverBudget(st)
	if len(over) != 1 || over[0].Owner != "team-c" {
		t.Fatalf("team-b has 30G and is within it, team-c has the 15G default: %+v", over)
	}
}

func TestNoBudgetsNoFlags(t *testing.T) {
	st := Check(map[string]int64{"a": 1 << 40}, nil)
	if st[0].HasMax || st[0].Over != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestTotalsSumAcrossDisks(t *testing.T) {
	snap := &scan.Snapshot{Items: []scan.Item{
		{Owner: "a", Size: 5, Mount: "/"}, {Owner: "a", Size: 7, Mount: "/srv/ci/data"}, {Owner: "b", Size: 1}, {Owner: "b", Size: -3},
	}}
	tt := Totals(snap)
	if tt["a"] != 12 || tt["b"] != 1 {
		t.Fatalf("%v", tt)
	}
}

func TestFreshTotalsDropsOwnersWithOnlyReusedItems(t *testing.T) {
	s := &scan.Snapshot{Items: []scan.Item{
		{Owner: "a", Size: 10, Reused: true},
		{Owner: "b", Size: 5, Reused: true},
		{Owner: "b", Size: 7},
	}}
	got := FreshTotals(s)
	if _, ok := got["a"]; ok || got["b"] != 12 {
		t.Fatalf("%v", got)
	}
}

func TestSharedServicesCountAgainstNoOwner(t *testing.T) {
	snap := &scan.Snapshot{Items: []scan.Item{
		{Owner: "ci-shared", Size: 10 << 30},
		{Owner: "ci-shared", Size: 50 << 30, Service: "athens"}, // a shared service: in no owner's total
		{Owner: config.ServiceOwner, Size: 7 << 30, Service: "bk"},
	}}
	if tot := Totals(snap); tot["ci-shared"] != 10<<30 || len(tot) != 1 {
		t.Fatalf("%v", tot)
	}
	if f := FreshTotals(snap); f["ci-shared"] != 10<<30 || len(f) != 1 {
		t.Fatalf("fresh %v", f)
	}
}

// A budget nobody enforces is a number on the page: the owner is "over" in the plain difference, but no rank
// tier, alert or budget plan may follow from it.
func TestUnenforcedBudgetIsInformationOnly(t *testing.T) {
	b := []config.Budget{{Owner: "ci-shared", Bytes: 80 << 30}}
	st := Check(map[string]int64{"ci-shared": 191 << 30}, b)
	if len(st) != 1 || st[0].Over != 111<<30 || st[0].Enforced {
		t.Fatalf("the difference is still reported, as not enforced: %+v", st)
	}
	if over := OverBudget(st); len(over) != 0 {
		t.Fatalf("an unenforced budget must not count as over budget: %+v", over)
	}
	b[0].Enforce = true
	if over := OverBudget(Check(map[string]int64{"ci-shared": 191 << 30}, b)); len(over) != 1 {
		t.Fatalf("enforce: true must count it: %+v", over)
	}
}

func TestEnforceFlagIsPerBudgetLine(t *testing.T) {
	b := []config.Budget{{Owner: "team-b", Bytes: 1 << 30, Enforce: true}, {Owner: "*", Bytes: 1 << 30}}
	over := OverBudget(Check(map[string]int64{"team-b": 2 << 30, "team-c": 2 << 30}, b))
	if len(over) != 1 || over[0].Owner != "team-b" {
		t.Fatalf("only team-b's own line is enforced, the * default is not: %+v", over)
	}
}
