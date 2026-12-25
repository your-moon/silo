// Package fleet merges the central fleet.yaml into one silo.yaml per host.
//
//	defaults: {any silo.yaml keys}
//	groups:   {NAME: {hosts: [..], any silo.yaml keys}}
//	hosts:    {NAME: {any silo.yaml keys}}
//	alerts:   {routes: [{match: {group|host|level}, webhook: URL}]}   (server-side routing, not a host key)
//	auto_cancel: {mode: off|observe|auto, ...}                        (server-side, not a host key)
//
// Merge order, lowest first: defaults, every group that lists the host (in the
// order the file lists the groups), the host's own entry. Maps merge key by
// key, lists and scalars replace. The server never writes this file.
package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	yaml "go.yaml.in/yaml/v4"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/config"
)

type group struct {
	Name  string
	Hosts []string
	Keys  map[string]any
}

// Fleet is a parsed fleet.yaml.
type Fleet struct {
	defaults map[string]any
	groups   []group
	hosts    map[string]map[string]any
	routes   []alerts.Route
	pools    map[string][]string
	gitlab   string
	ui       []string
	cancel   AutoCancelConfig // with the defaults filled in
}

// AutoCancelConfig is auto_cancel: which redundant pipelines the server cancels in GitLab, and which it never touches.
type AutoCancelConfig struct {
	Mode             string   `yaml:"mode,omitempty"`                    // off (default) | observe | auto
	SameCommitPushMR *bool    `yaml:"same_commit_push_and_mr,omitempty"` // nil: true
	SupersededMR     *bool    `yaml:"superseded_mr,omitempty"`           // nil: true
	ProtectBranches  []string `yaml:"protect_branches,omitempty"`        // path.Match patterns; nil: the default list
	ProtectJobs      []string `yaml:"protect_jobs,omitempty"`            // parts of job names; nil: the default list
	MinAgeSeconds    int      `yaml:"min_age_seconds,omitempty"`         // 0: the default
}

// The modes of auto_cancel.
const (
	AutoCancelOff     = "off"
	AutoCancelObserve = "observe"
	AutoCancelAuto    = "auto"
)

const autoCancelMinAge = 10 // seconds

// UnmarshalYAML refuses unknown keys: a misspelled guard must not silently leave a pipeline unprotected.
func (c *AutoCancelConfig) UnmarshalYAML(n *yaml.Node) error {
	type plain AutoCancelConfig
	return n.Load((*plain)(c), yaml.WithV3Defaults(), yaml.WithKnownFields())
}

// filled checks the config and puts the defaults in. A nil one is off.
func (c *AutoCancelConfig) filled() (AutoCancelConfig, error) {
	var out AutoCancelConfig
	if c != nil {
		out = *c
	}
	switch out.Mode {
	case "":
		out.Mode = AutoCancelOff
	case AutoCancelOff, AutoCancelObserve, AutoCancelAuto:
	default:
		return out, fmt.Errorf("auto_cancel.mode: want off, observe or auto, got %q", out.Mode)
	}
	if out.MinAgeSeconds < 0 {
		return out, fmt.Errorf("auto_cancel.min_age_seconds: %d is negative", out.MinAgeSeconds)
	}
	if out.MinAgeSeconds == 0 {
		out.MinAgeSeconds = autoCancelMinAge
	}
	yes, also := true, true
	if out.SameCommitPushMR == nil {
		out.SameCommitPushMR = &yes
	}
	if out.SupersededMR == nil {
		out.SupersededMR = &also
	}
	if out.ProtectBranches == nil {
		out.ProtectBranches = []string{"main", "master", "dev", "develop", "release/*", "prod*"}
	}
	if out.ProtectJobs == nil {
		out.ProtectJobs = []string{"deploy", "release", "publish", "migrate"}
	}
	for _, p := range out.ProtectBranches {
		if _, err := path.Match(p, ""); err != nil || strings.TrimSpace(p) == "" {
			return out, fmt.Errorf("auto_cancel.protect_branches: %q is not a branch name or pattern", p)
		}
	}
	for _, j := range out.ProtectJobs {
		if strings.TrimSpace(j) == "" {
			return out, fmt.Errorf("auto_cancel.protect_jobs: a job name is empty")
		}
	}
	return out, nil
}

type file struct {
	Alerts struct {
		Routes []alerts.Route `yaml:"routes"`
	} `yaml:"alerts"`
	// RunnerPools names runners (runner_name from the runner journal) that accept the same jobs. The CI
	// speed section compares job times only inside one pool.
	RunnerPools map[string][]string `yaml:"runner_pools"`
	// GitlabURL is the GitLab that job tokens are verified against (`silo memo`). Empty: memo lookups miss.
	GitlabURL string `yaml:"gitlab_url"`
	// UIProjects are the groups and projects the web app may name; empty: all.
	UIProjects []string `yaml:"ui_projects"`
	// AutoCancel makes the server cancel redundant pipelines. Missing: off.
	AutoCancel *AutoCancelConfig         `yaml:"auto_cancel,omitempty"`
	Defaults   map[string]any            `yaml:"defaults"`
	Groups     yaml.Node                 `yaml:"groups"`
	Hosts      map[string]map[string]any `yaml:"hosts"`
}

// Resolved is one host's merged config.
type Resolved struct {
	Host   string
	YAML   []byte // the merged config as YAML text
	SHA256 string // of YAML
	Listed bool   // the host is named in a group or under hosts:
	Groups []string
	Cfg    *config.Config
}

// Parse reads and validates fleet.yaml text: every key must be a silo.yaml
// key and the merged result of every listed host must compile.
func Parse(b []byte) (*Fleet, error) {
	var f file
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	fl := &Fleet{defaults: f.Defaults, hosts: f.Hosts, routes: f.Alerts.Routes, pools: f.RunnerPools, gitlab: strings.TrimRight(f.GitlabURL, "/"), ui: f.UIProjects}
	if g := fl.gitlab; g != "" && !strings.HasPrefix(g, "https://") && !strings.HasPrefix(g, "http://") {
		return nil, fmt.Errorf("gitlab_url: want an http(s) URL, got %q", f.GitlabURL)
	}
	if err := validateUIProjects(fl.ui); err != nil {
		return nil, err
	}
	var err error
	if fl.cancel, err = f.AutoCancel.filled(); err != nil {
		return nil, err
	}
	if err := validatePools(fl.pools); err != nil {
		return nil, err
	}
	if fl.defaults == nil {
		fl.defaults = map[string]any{}
	}
	if fl.hosts == nil {
		fl.hosts = map[string]map[string]any{}
	}
	if g := f.Groups; g.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(g.Content); i += 2 {
			var keys map[string]any
			if err := g.Content[i+1].Decode(&keys); err != nil {
				return nil, fmt.Errorf("groups.%s: %w", g.Content[i].Value, err)
			}
			gr := group{Name: g.Content[i].Value, Keys: keys}
			if gr.Keys == nil {
				gr.Keys = map[string]any{}
			}
			if raw, ok := gr.Keys["hosts"]; ok {
				list, ok := raw.([]any)
				if !ok {
					return nil, fmt.Errorf("groups.%s.hosts: want a list of host names", gr.Name)
				}
				for _, h := range list {
					s, ok := h.(string)
					if !ok || s == "" {
						return nil, fmt.Errorf("groups.%s.hosts: %v is not a host name", gr.Name, h)
					}
					gr.Hosts = append(gr.Hosts, s)
				}
				delete(gr.Keys, "hosts")
			}
			fl.groups = append(fl.groups, gr)
		}
	} else if g.Kind != 0 {
		return nil, fmt.Errorf("groups: want a map of NAME: {hosts: [...]}")
	}
	for i, r := range fl.routes {
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("alerts.routes[%d]: %w", i, err)
		}
		if g := r.Match.Group; g != "" && fl.Members(g) == nil {
			return nil, fmt.Errorf("alerts.routes[%d]: match.group %q is not a group in this file", i, g)
		}
	}
	for _, h := range fl.Hosts() {
		if _, err := fl.Resolve(h); err != nil {
			return nil, err
		}
	}
	// defaults alone (how an unlisted host is served) must also be valid.
	if _, err := fl.Resolve(""); err != nil {
		return nil, err
	}
	return fl, nil
}

// Load reads fleet.yaml from path.
func Load(path string) (*Fleet, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fl, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return fl, nil
}

// Hosts lists every host the file names, sorted.
func (f *Fleet) Hosts() []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, g := range f.groups {
		for _, h := range g.Hosts {
			add(h)
		}
	}
	for h := range f.hosts {
		add(h)
	}
	sortStrings(out)
	return out
}

// Listed reports whether fleet.yaml names the host.
func (f *Fleet) Listed(host string) bool {
	if _, ok := f.hosts[host]; ok {
		return true
	}
	for _, g := range f.groups {
		for _, h := range g.Hosts {
			if h == host {
				return true
			}
		}
	}
	return false
}

// Resolve merges the layers for host. A host the file does not name gets the
// defaults with mode forced to observe: a new host does nothing to its disks
// until an operator lists it.
func (f *Fleet) Resolve(host string) (*Resolved, error) {
	merged := clone(f.defaults)
	r := &Resolved{Host: host, Listed: host != "" && f.Listed(host)}
	for _, g := range f.groups {
		for _, h := range g.Hosts {
			if h == host {
				merged = Merge(merged, g.Keys)
				r.Groups = append(r.Groups, g.Name)
				break
			}
		}
	}
	if own, ok := f.hosts[host]; ok {
		merged = Merge(merged, own)
	}
	if !r.Listed {
		merged["mode"] = config.ModeObserve
	}
	b, err := yaml.Marshal(merged)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Parse(b, true)
	if err != nil {
		if host == "" {
			return nil, fmt.Errorf("defaults: %w", err)
		}
		return nil, fmt.Errorf("host %s: %w", host, err)
	}
	sum := sha256.Sum256(b)
	r.YAML, r.SHA256, r.Cfg = b, hex.EncodeToString(sum[:]), cfg
	return r, nil
}

// Merge returns base overlaid with over: maps merge key by key, everything
// else (lists, scalars) in over replaces base. Neither argument is changed.
func Merge(base, over map[string]any) map[string]any {
	out := clone(base)
	for k, v := range over {
		if om, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = Merge(bm, om)
				continue
			}
			out[k] = clone(om)
			continue
		}
		out[k] = cloneVal(v)
	}
	return out
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneVal(v)
	}
	return out
}

func cloneVal(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return clone(x)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = cloneVal(x[i])
		}
		return out
	}
	return v
}

func sortStrings(s []string) { sort.Strings(s) }

// Members lists the hosts of a group (nil when name is not a group). A host name is not a group.
func (f *Fleet) Members(name string) []string {
	for _, g := range f.groups {
		if g.Name == name {
			out := append([]string(nil), g.Hosts...)
			sortStrings(out)
			return out
		}
	}
	return nil
}

// Routes are the alert routes of the file: each alert goes to every route it
// matches. Empty when the file has none (no webhook is ever called).
func (f *Fleet) Routes() []alerts.Route { return append([]alerts.Route(nil), f.routes...) }

// GitlabURL is gitlab_url: where job tokens are verified. Empty when the file has none.
func (f *Fleet) GitlabURL() string { return f.gitlab }

// AutoCancel is auto_cancel with its defaults filled in; off without a file or without the key.
func (f *Fleet) AutoCancel() AutoCancelConfig {
	if f == nil {
		out, _ := (*AutoCancelConfig)(nil).filled()
		return out
	}
	out := f.cancel
	same, superseded := *f.cancel.SameCommitPushMR, *f.cancel.SupersededMR
	out.SameCommitPushMR, out.SupersededMR = &same, &superseded
	out.ProtectBranches = append([]string(nil), out.ProtectBranches...)
	out.ProtectJobs = append([]string(nil), out.ProtectJobs...)
	return out
}

// RunnerPools is the runner_pools map: pool name -> runner names. Empty when the file has none.
func (f *Fleet) RunnerPools() map[string][]string {
	out := map[string][]string{}
	for p, rs := range f.pools {
		out[p] = append([]string(nil), rs...)
	}
	return out
}

// validatePools refuses an empty pool or runner name, and a runner in two pools (its jobs would be compared
// against two different sets).
func validatePools(pools map[string][]string) error {
	in := map[string]string{}
	for _, pool := range sortedKeys(pools) {
		if pool == "" {
			return fmt.Errorf("runner_pools: a pool needs a name")
		}
		for _, r := range pools[pool] {
			if r == "" {
				return fmt.Errorf("runner_pools.%s: a runner name is empty", pool)
			}
			if other, dup := in[r]; dup {
				return fmt.Errorf("runner_pools: runner %q is in both %q and %q", r, other, pool)
			}
			in[r] = pool
		}
	}
	return nil
}

func sortedKeys(m map[string][]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

// GroupsOf lists the groups that name the host, in file order.
func (f *Fleet) GroupsOf(host string) []string {
	var out []string
	for _, g := range f.groups {
		for _, h := range g.Hosts {
			if h == host {
				out = append(out, g.Name)
				break
			}
		}
	}
	return out
}

// GroupNames lists every group, sorted.
func (f *Fleet) GroupNames() []string {
	var out []string
	for _, g := range f.groups {
		out = append(out, g.Name)
	}
	sortStrings(out)
	return out
}
