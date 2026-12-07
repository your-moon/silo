package apply

import (
	"strings"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

// Policy is the single answer to "may this item be evicted?". `silo apply`, `silo plan`, the host page and
// every report build their plan through Options, so they cannot disagree: an item apply would refuse (measure
// only, excluded, under a service, on a read-only clean root, a volume that may hold data, a keep rule, too
// recent) is never shown as something the cleanup will do.
type Policy struct {
	cfg      *config.Config
	badRoots []string
}

// NewPolicy builds the policy of cfg. badRoots are the clean roots the apply unit's sandbox cannot write.
func NewPolicy(cfg *config.Config, badRoots []string) Policy {
	return Policy{cfg: cfg, badRoots: badRoots}
}

// Allowed reports whether path is under a clean: true cache entry and not excluded or part of a service.
func (p Policy) Allowed(path string) bool {
	return AllowedPath(p.cfg.CleanPaths())(path) && !p.cfg.Excluded(path)
}

// Veto is plan.Options.Veto: the non-empty reason an item is never evicted.
func (p Policy) Veto() func(scan.Item) string {
	base := Veto(p.Allowed, p.cfg.VolumeRegexes())
	return func(it scan.Item) string {
		if why := base(it); why != "" {
			return why
		}
		if it.Kind == scan.KindDir {
			for _, r := range p.badRoots {
				if within(it.Path, r) {
					return SandboxProblem(r)
				}
			}
		}
		return ""
	}
}

// Options fills the policy-driven fields of base: keep rules, the veto, weights and the budgets that rank.
// Every caller that plans cleanup starts from it.
func (p Policy) Options(base plan.Options) plan.Options {
	base.Keep = p.cfg
	base.Veto = p.Veto()
	base.Weight = p.cfg.Weight
	base.RankBudgets = p.cfg.Budgets
	return base
}

// SandboxRoots reads the clean roots back out of the problem lines a snapshot carries
// (Agent.SandboxProblems), so the page applies the same sandbox veto as the host.
func SandboxRoots(problems []string) []string {
	var out []string
	for _, line := range problems {
		rest, ok := strings.CutPrefix(line, sandboxPrefix)
		if !ok {
			continue
		}
		if root, _, ok := strings.Cut(rest, sandboxSuffix); ok && root != "" {
			out = append(out, root)
		}
	}
	return out
}
