package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/pool"
	"github.com/your-moon/silo/internal/report"
	"github.com/your-moon/silo/internal/units"
)

const (
	doctorTimeout = 10 * time.Second
	doctorMaxBody = 64 << 20

	// Below these a figure is reported as a hint, or not at all: a few lookups say nothing about a cache.
	doctorWarnS        = 3600 // time lost in the week that is worth a warning
	doctorMinLookups   = 50
	doctorLowHitPct    = 30
	doctorMinLeases    = 10
	doctorLowLeaseRate = 0.5
	doctorUnownedShown = 3
)

const sevInfo = "info" // besides alerts.Crit and alerts.Warn

// The categories, in the order they are printed.
const (
	catUnchecked = "unchecked"
	catHealth    = "health"
	catQueue     = "queue"
	catPipelines = "pipelines"
	catSlowdowns = "slowdowns"
	catStorage   = "storage"
)

var doctorSections = []struct{ cat, title string }{
	{catUnchecked, "Not checked"},
	{catHealth, "Host health"},
	{catQueue, "Queue and fast lane"},
	{catPipelines, "Duplicate pipelines and flaky jobs"},
	{catSlowdowns, "Recent slowdowns"},
	{catStorage, "Caches and storage"},
}

// Finding is one thing to fix. The impact is what it cost in the server's window, 0 when that is not known.
type Finding struct {
	Severity    string // crit, warn or info
	Category    string
	Title       string
	Detail      string
	Action      string
	ImpactS     float64 // seconds
	ImpactBytes int64
}

// doctorData is what the server said. An endpoint that did not answer is nil, and then nothing is concluded from it.
type doctorData struct {
	server   string
	hosts    *[]pool.HostSummary
	insights *report.InsightsPage
	caches   *report.CachesPage
	jobs     *report.JobTimesPage
	failed   []Finding
}

func cmdDoctor(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	server := fs.String("server", os.Getenv("SILO_URL"), "pool server URL (default $SILO_URL)")
	asJSON := fs.Bool("json", false, "print every finding as JSON")
	strict := fs.Bool("strict", false, "exit 1 if any finding is critical")
	top := fs.Int("top", 5, "findings per category in the text output (0 = all)")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("doctor takes no arguments, got %q", fs.Arg(0))
	}
	if *top < 0 {
		return errors.New("--top must be 0 (all) or more")
	}
	base := strings.TrimRight(strings.TrimSpace(*server), "/")
	if base == "" {
		return errors.New("doctor needs --server or $SILO_URL")
	}
	if u, err := url.Parse(base); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("--server must be a URL like http://192.0.2.10:4180")
	}
	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	d, err := doctorFetch(ctx, base)
	if err != nil {
		return err
	}
	found := diagnose(d)
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(found); err != nil {
			return err
		}
	} else if err := doctorText(stdout, d, found, *top); err != nil {
		return err
	}
	if *strict && slices.ContainsFunc(found, func(f Finding) bool { return f.Severity == alerts.Crit }) {
		return errAlertsCrit
	}
	return nil
}

// doctorFetch asks every endpoint at once. It fails only when none of them answered.
func doctorFetch(ctx context.Context, base string) (*doctorData, error) {
	d := &doctorData{server: base}
	parts := []struct {
		path, what string
		get        func(path string) error
	}{
		{"/api/v1/hosts", "host alerts and versions", func(p string) error { return doctorGet(ctx, base+p, &d.hosts) }},
		{"/api/v1/ui/insights", "queues, duplicate pipelines, flaky jobs and unowned disk", func(p string) error { return doctorGet(ctx, base+p, &d.insights) }},
		{"/api/v1/ui/caches", "caches, warm databases and pre-warmed images", func(p string) error { return doctorGet(ctx, base+p, &d.caches) }},
		{"/api/v1/ui/jobs", "slowdowns", func(p string) error { return doctorGet(ctx, base+p, &d.jobs) }},
	}
	errs := make([]error, len(parts))
	var wg sync.WaitGroup
	for i, p := range parts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = p.get(p.path)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			d.failed = append(d.failed, Finding{Severity: alerts.Warn, Category: catUnchecked, Title: "No answer about " + parts[i].what,
				Detail: "GET " + parts[i].path + ": " + err.Error(), Action: "Check that silo serve is up and not older than this silo, then run doctor again."})
		}
	}
	if len(d.failed) == len(parts) {
		return nil, fmt.Errorf("the pool server did not answer: %w", errs[0])
	}
	return d, nil
}

// doctorGet reads one endpoint. *out stays nil on any error, so half an answer is never diagnosed.
func doctorGet[T any](ctx context.Context, u string, out **T) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) { // without the URL, which the caller names
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server said %s", resp.Status)
	}
	var v *T
	if err := json.NewDecoder(io.LimitReader(resp.Body, doctorMaxBody)).Decode(&v); err != nil {
		return fmt.Errorf("not the JSON expected: %w", err)
	}
	if v == nil {
		return errors.New("not the JSON expected: null")
	}
	*out = v
	return nil
}

// diagnose turns the answers into findings: by category, in each the most severe and then the costliest first.
func diagnose(d *doctorData) []Finding {
	out := append([]Finding{}, d.failed...)
	if d.hosts != nil {
		out = append(out, hostFindings(d.server, *d.hosts)...)
	}
	if d.insights != nil {
		out = append(out, queueFindings(d.insights)...)
		out = append(out, repeatFindings(d.server, d.insights)...)
		out = append(out, unownedFindings(d.insights)...)
	}
	if d.jobs != nil {
		out = append(out, slowFindings(d.jobs)...)
	}
	if d.caches != nil {
		out = append(out, dbFindings(d.caches)...)
		out = append(out, cacheFindings(d)...)
	}
	order := map[string]int{}
	for i, s := range doctorSections {
		order[s.cat] = i
	}
	sev := map[string]int{alerts.Crit: 0, alerts.Warn: 1, sevInfo: 2}
	slices.SortStableFunc(out, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(order[a.Category], order[b.Category]), cmp.Compare(sev[a.Severity], sev[b.Severity]),
			cmp.Compare(b.ImpactS, a.ImpactS), cmp.Compare(b.ImpactBytes, a.ImpactBytes))
	})
	return out
}

// ---- host health ----

func hostFindings(server string, hosts []pool.HostSummary) []Finding {
	if len(hosts) == 0 {
		return []Finding{{Severity: alerts.Warn, Category: catHealth, Title: "No host has sent a scan", Detail: "There is nothing to diagnose until one does.",
			Action: "Enroll a host: see silo join."}}
	}
	var out []Finding
	versions := map[string][]string{}
	for _, h := range hosts {
		for _, a := range h.Alerts {
			f := Finding{Severity: a.Level, Category: catHealth, Title: h.Host + ": " + a.Message}
			f.Detail, f.Action = alertAdvice(server, h, a)
			out = append(out, f)
		}
		v := "too old to say"
		if h.Agent != nil && h.Agent.Version != "" {
			v = h.Agent.Version
		}
		versions[v] = append(versions[v], h.Host)
	}
	if len(versions) > 1 {
		var parts []string
		for v, hs := range versions {
			slices.Sort(hs)
			parts = append(parts, v+" on "+strings.Join(hs, ", "))
		}
		slices.Sort(parts)
		out = append(out, Finding{Severity: alerts.Warn, Category: catHealth, Title: fmt.Sprintf("Hosts run %d different versions of silo", len(versions)),
			Detail: strings.Join(parts, "; ") + ".", Action: "On the hosts that are behind: curl -fsS " + server + "/install.sh | sudo sh -s -- agent"})
	}
	return out
}

var warnsAt = regexp.MustCompile(`at or above (\d+)%`)

// alertAdvice is what to do about one alert, by its key ("<host>/<kind>[:<what>]").
func alertAdvice(server string, h pool.HostSummary, a pool.AlertOut) (detail, action string) {
	kind, what, _ := strings.Cut(strings.TrimPrefix(a.Key, h.Host+"/"), ":")
	page := server + "/hosts/" + url.PathEscape(h.Host)
	mode := ""
	if h.Agent != nil && h.Agent.Mode != "" && h.Agent.Mode != "auto" {
		mode = fmt.Sprintf(" The host is in mode %s: cleanup removes nothing before that is auto.", h.Agent.Mode)
	}
	switch kind {
	case "disk-warn", "disk-crit":
		if alerts.CleanupIdle(a.Message) {
			return "min_free is too small for the warning level: the alert stays while cleanup has no reason to act." + mode, raiseMinFree(h, what, a.Message)
		}
		return strings.TrimSpace(mode), "Run silo plan on the host to see what may go, or open " + page + "."
	case "days-full", "budget", "overcommitted":
		return strings.TrimSpace(mode), "See what grew on " + page + "."
	case "stale":
		return "What this report says about the host is as old as that scan.", "On the host: systemctl status silo-scan.timer, then journalctl -u silo-scan."
	case "apply-failed", "apply-below", "apply-error":
		return strings.TrimSpace(mode), "On the host: journalctl -u silo-apply. What it may not remove is on " + page + "."
	case "config-refused", "config-fallback":
		return "", "Check what the server gives it: silo config show " + h.Host + "."
	case "sandbox":
		return "", "Install again on the host, which rewrites the directories cleanup may write: curl -fsS " + server + "/install.sh | sudo sh -s -- agent"
	case "partial":
		return "", "On the host: journalctl -u silo-scan says which collector failed."
	}
	return "", "See " + page + "."
}

// raiseMinFree is the setting that starts cleanup at the percentage the disk warns at.
func raiseMinFree(h pool.HostSummary, mount, message string) string {
	m := warnsAt.FindStringSubmatch(message)
	for _, d := range h.Disks {
		if d.Mount != mount || m == nil {
			continue
		}
		pct, _ := strconv.ParseFloat(m[1], 64)
		gib := math.Ceil((100 - pct) / 100 * float64(d.Used+d.Free) / (1 << 30))
		return fmt.Sprintf("Raise it in the disks list of %s (fleet.yaml), so that cleanup starts at %s%%:\ndisks:\n  - {mount: %s, min_free: %.0fGiB}", h.Host, m[1], yamlScalar(mount), gib)
	}
	return "Raise disks.min_free of " + mount + " for " + h.Host + " in fleet.yaml."
}

// ---- queue ----

func queueFindings(p *report.InsightsPage) []Finding {
	var out []Finding
	if w := p.Worst; w != nil && w.TotalS >= 1 {
		out = append(out, Finding{Severity: bySize(w.TotalS), Category: catQueue, ImpactS: w.TotalS,
			Title:  fmt.Sprintf("Jobs waited %s for runner %s on %s, the busiest", lost(w.TotalS), w.Runner, w.Host),
			Detail: fmt.Sprintf("%d jobs, and 1 in 10 waited over %s.%s", w.Jobs, lost(w.P90S), together(p, "queue", "The waits for all runners")),
			Action: "Raise its limit (and concurrent) in config.toml if the host has room, or register the same tags on another host."})
	}
	for _, l := range p.Lanes {
		out = append(out, Finding{Severity: bySize(l.WaitS), Category: catQueue, ImpactS: l.WaitS,
			Title:  fmt.Sprintf("%s :: %s takes %s but waited %s in all", l.Project, l.Job, lost(l.P50S), lost(l.WaitS)),
			Detail: fmt.Sprintf("%d runs behind long jobs on %s (%s); 1 in 10 waited over %s.", l.Runs, l.Runner, l.Host, lost(l.WaitP90S)),
			Action: fmt.Sprintf("Register a runner kept for short jobs and give the job its tag in .gitlab-ci.yml:\n%s:\n  tags: [fast]", yamlScalar(ciJobKey(l.Job)))})
	}
	if p.LanesMore > 0 {
		out = append(out, Finding{Severity: sevInfo, Category: catQueue, Title: count(p.LanesMore, "more short job") + " in a long line",
			Detail: "The server lists only the longest waits.", Action: "Move the ones above first."})
	}
	if !p.Named {
		out = append(out, Finding{Severity: sevInfo, Category: catQueue, Title: "Job names are not known",
			Detail: "Short jobs in a long line, flaky jobs and duplicate pipelines could not be looked for.", Action: "Start silo serve with --gitlab-token-file (a token with read_api)."})
	}
	return out
}

// parallelSuffix is what GitLab adds to the name of a job with parallel: or parallel:matrix.
var parallelSuffix = regexp.MustCompile(`(: \[.*\]| \d+/\d+)$`)

// ciJobKey is a job's key in .gitlab-ci.yml.
func ciJobKey(name string) string { return parallelSuffix.ReplaceAllString(name, "") }

var plainYAML = regexp.MustCompile(`^[A-Za-z_/][A-Za-z0-9_./ -]*[A-Za-z0-9_/]$|^/$`)

// yamlScalar quotes a string when YAML needs it.
func yamlScalar(s string) string {
	if plainYAML.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// ---- duplicate pipelines and flaky jobs ----

const oncePerCommit = `workflow:
  rules:
    - if: $CI_PIPELINE_SOURCE == "push" && $CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS
      when: never
    - when: always`

func repeatFindings(server string, p *report.InsightsPage) []Finding {
	var out []Finding
	for i, c := range p.Copies {
		f := Finding{Severity: bySize(c.S), Category: catPipelines, ImpactS: c.S,
			Title:  fmt.Sprintf("%s: %s ran twice, which took %s", c.Project, count(c.Commits, "commit"), lost(c.S)),
			Detail: fmt.Sprintf("Several pipelines ran the same jobs at the same time%s.", example(server, c.ExamplePipelineID))}
		if c.PushAndMR {
			f.Action = "A push and its merge request each start a pipeline. Drop the first when there is the second, in .gitlab-ci.yml (if it has workflow rules already, add only the first rule, on top):\n" + oncePerCommit
		} else {
			f.Action = "Something else starts a second pipeline. Keep one with workflow: rules, and let auto-cancel stop outdated ones:\ndefault:\n  interruptible: true"
		}
		if i == 0 {
			f.Detail += together(p, "copies", "The copies of all projects")
		}
		out = append(out, f)
	}
	for i, x := range p.Flaky {
		f := Finding{Severity: bySize(x.WastedS), Category: catPipelines, ImpactS: x.WastedS,
			Title:  fmt.Sprintf("%s :: %s is flaky, which took %s", x.Project, x.Job, lost(x.WastedS)),
			Detail: fmt.Sprintf("Failed and passed on the same commit in %d of %d runs (%s)%s.", x.Flakes, x.Runs, percent(x.FlakeRate), example(server, x.ExamplePipelineID)),
			Action: "Fix the test, or set allow_failure: true on the job until it is."}
		if i == 0 {
			f.Detail += together(p, "flaky", "The flaky failures of all jobs")
		}
		out = append(out, f)
	}
	if n := p.CopiesMore + p.FlakyMore; n > 0 {
		out = append(out, Finding{Severity: sevInfo, Category: catPipelines, Title: count(n, "more project or job") + " with repeated work",
			Detail: "The server lists only the costliest.", Action: "Fix the ones above first."})
	}
	return out
}

// together says what one kind of waste came to over everything, which the lists, cut to their longest, do not.
func together(p *report.InsightsPage, key, what string) string {
	for _, w := range p.Ranked {
		if w.Key == key && w.S > 0 {
			return fmt.Sprintf(" %s took %s together.", what, lost(w.S))
		}
	}
	return ""
}

func example(server string, id int64) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf(", for example %s/?open=%d", server, id)
}

// ---- slowdowns ----

func slowFindings(p *report.JobTimesPage) []Finding {
	var out []Finding
	for _, s := range p.Slowed {
		out = append(out, Finding{Severity: alerts.Warn, Category: catSlowdowns, Title: fmt.Sprintf("%s :: %s takes %.1fx as long as before", s.Project, s.Job, s.By),
			Detail: capital(s.Note) + ".", Action: "Look at what was merged or evicted in the last 48 hours."})
	}
	if p.SlowedMore > 0 {
		out = append(out, Finding{Severity: sevInfo, Category: catSlowdowns, Title: count(p.SlowedMore, "more job") + " got slower",
			Detail: "The server lists only the costliest. Many at once point to a host or a cache, not to the code.", Action: "Compare the hosts they ran on."})
	}
	for _, s := range p.Slow {
		out = append(out, Finding{Severity: alerts.Warn, Category: catSlowdowns, Title: s.Project + " is slower on one runner of its pool",
			Detail: capital(s.Note) + ".", Action: "Compare the two hosts' load and caches; take the project's tag off the slow one if it stays so."})
	}
	return out
}

// ---- caches and storage ----

const hookSetup = "Turn it on for every job of a runner, in its config.toml (a docker executor also needs the binary mounted, see docs/build-cache.md):\n" + `environment = ["SILO_URL=%s"]
pre_build_script = 'eval "$(/usr/local/bin/silo hook env)"'`

// dbFindings are the silo db engines: one that is down is a host's health, one that builds too often costs time.
func dbFindings(p *report.CachesPage) []Finding {
	var out []Finding
	for _, h := range p.DBs {
		if h.Bad {
			out = append(out, Finding{Severity: alerts.Warn, Category: catHealth, Title: h.Host + ": the warm database engine is not healthy", Detail: capital(h.Note) + ".",
				Action: "On the host: systemctl status silo-db, then journalctl -u silo-db."})
			continue
		}
		hits, builds, most, worst := 0, 0, 0, ""
		for _, q := range h.Projects {
			n, b := atoi(q.Hits), atoi(q.Builds)
			hits, builds = hits+n, builds+b
			if b > most {
				most, worst = b, q.Project
			}
		}
		n := hits + builds
		if n < doctorMinLeases || float64(hits) >= doctorLowLeaseRate*float64(n) {
			continue
		}
		out = append(out, Finding{Severity: alerts.Warn, Category: catStorage, Title: fmt.Sprintf("%s: only %s of %d database leases were a copy of a template", h.Host, percent(float64(hits)/float64(n)), n),
			Detail: fmt.Sprintf("The rest ran the migrations again, most often for %s (%s).", worst, count(most, "build")),
			Action: "Keep what changes from job to job out of --migrate and --key-files, and raise max_templates if templates are dropped too early."})
	}
	return out
}

func cacheFindings(d *doctorData) []Finding {
	p := d.caches
	var out []Finding
	add := func(sev, title, detail, action string, bytes int64) {
		out = append(out, Finding{Severity: sev, Category: catStorage, Title: title, Detail: detail, Action: action, ImpactBytes: bytes})
	}
	hook := fmt.Sprintf(hookSetup, d.server)
	used := false
	for _, b := range p.BuildCache {
		hits, misses := atoi(b.Hits), atoi(b.Misses)
		used = used || hits+misses+atoi(b.Entries)+atoi(b.Puts) > 0
		if n := hits + misses; n >= doctorMinLookups && 100*hits < doctorLowHitPct*n {
			add(alerts.Warn, fmt.Sprintf("The %s build cache answers only %s of %d lookups", b.Proto, percent(float64(hits)/float64(n)), n),
				fmt.Sprintf("It holds %s entries, %s; %s were stored and %s refused.", b.Entries, b.Size, b.Puts, b.Rejected),
				"Check that the default branch's jobs store to it and that all jobs use the same toolchain and flags. silo hook env in the runners' pre_build_script sets every job up alike.", 0)
		}
	}
	if !used {
		add(alerts.Warn, "The remote build cache is empty", "No job of any project has used it, so every host compiles for itself.", hook, 0)
	}
	if d.insights != nil && d.insights.Copied > 0 {
		add(bySizeOf(d.insights.CopyBytes), fmt.Sprintf("%s kept on several hosts, %s beyond the largest copy of each", count(d.insights.Copied, "cache"), units.Human(d.insights.CopyBytes)),
			dupList(p), "Share build results through the pool server instead of a copy per host: silo hook env in the runners' pre_build_script.", d.insights.CopyBytes)
	} else if d.insights == nil && len(p.Dups) > 0 {
		add(sevInfo, count(len(p.Dups), "cache")+" kept on several hosts", dupList(p), "Share build results through the pool server instead of a copy per host: silo hook env in the runners' pre_build_script.", 0)
	}
	for _, w := range p.Warm {
		if w.Cold != "" {
			add(sevInfo, w.Project+" is "+w.Cold, "Another host of the same runner pool keeps it, so the same job is slower here.",
				"Tag the project's jobs for the hosts that keep its cache, or share it through the pool server (silo hook env).", 0)
		}
	}
	for _, w := range p.Prewarm {
		if w.Bad {
			add(alerts.Warn, fmt.Sprintf("%s: %s is not pre-warmed", w.Host, w.Image), capital(w.State)+".", "Check the image name in prewarm.images and that the host may pull it.", 0)
		}
	}
	if len(p.Prewarm) == 0 && (d.hosts == nil || len(*d.hosts) > 0) {
		add(sevInfo, "No base images are pre-warmed", "The first job after a cleanup waits for the pull of its image.",
			"List the images most jobs start from in fleet.yaml:\nprewarm:\n  images: ['docker.io/library/golang:1.24']", 0)
	}
	return out
}

// dupList names the largest duplicates and where they are.
func dupList(p *report.CachesPage) string {
	var parts []string
	for i, g := range p.Dups {
		if i == doctorUnownedShown {
			break
		}
		parts = append(parts, g.Identity+" ("+strings.Join(g.Hosts, "; ")+")")
	}
	if len(parts) == 0 {
		return ""
	}
	return "The largest: " + strings.Join(parts, ", ") + "."
}

func unownedFindings(p *report.InsightsPage) []Finding {
	if len(p.Unowned) == 0 {
		return nil
	}
	var bytes int64
	var largest []string
	for i, u := range p.Unowned {
		bytes += u.Size
		if i < doctorUnownedShown {
			largest = append(largest, fmt.Sprintf("%s on %s (%s)", u.Name, u.Host, units.Human(u.Size)))
		}
	}
	for _, w := range p.Ranked {
		if w.Key == "unowned" { // with those the list has no room for
			bytes = max(bytes, w.Bytes)
		}
	}
	return []Finding{{Severity: bySizeOf(bytes), Category: catStorage, ImpactBytes: bytes,
		Title:  fmt.Sprintf("%s of disk has no owner (%s)", units.Human(bytes), count(len(p.Unowned)+p.UnownedMore, "item")),
		Detail: "Cleanup leaves it alone however full the disk is. The largest: " + strings.Join(largest, ", ") + ".",
		Action: "Name the owners in fleet.yaml:\n" + strings.TrimSpace(p.OwnersYAML)}}
}

// ---- text ----

func doctorText(w io.Writer, d *doctorData, found []Finding, top int) error {
	var b strings.Builder
	n := map[string]int{}
	by := map[string][]Finding{}
	for _, f := range found {
		n[f.Severity]++
		by[f.Category] = append(by[f.Category], f)
	}
	fmt.Fprintf(&b, "silo doctor: %s", d.server)
	if d.hosts != nil {
		fmt.Fprintf(&b, ", %s", count(len(*d.hosts), "host"))
	}
	fmt.Fprintf(&b, "\n%d critical, %s, %s\n", n[alerts.Crit], count(n[alerts.Warn], "warning"), count(n[sevInfo], "hint"))
	if len(found) == 0 {
		b.WriteString("\nNothing to fix.\n")
	}
	for _, s := range doctorSections {
		fs := by[s.cat]
		if len(fs) == 0 {
			continue
		}
		more := 0
		if top > 0 && len(fs) > top && s.cat != catUnchecked { // what was not looked at is never left out
			fs, more = fs[:top], len(fs)-top
		}
		fmt.Fprintf(&b, "\n%s\n", strings.ToUpper(s.title))
		for _, f := range fs {
			fmt.Fprintf(&b, "\n  %-4s  %s\n", strings.ToUpper(f.Severity), printable(f.Title, false))
			indent(&b, "        ", f.Detail)
			indent(&b, "     -> ", f.Action)
		}
		if more > 0 {
			fmt.Fprintf(&b, "\n  %d more: --top 0 lists all\n", more)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// indent writes s with the lead before its first line and as much space before the others.
func indent(b *strings.Builder, lead, s string) {
	if s == "" {
		return
	}
	for _, line := range strings.Split(printable(s, true), "\n") {
		b.WriteString(lead + line + "\n")
		lead = "        "
	}
}

// printable drops control characters: job and item names are other people's text, and this goes to a terminal.
func printable(s string, lines bool) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) || lines && r == '\n' {
			return r
		}
		return ' '
	}, s)
}

// lost is a time in the largest unit that fits: "45s", "12 min", "31.4 h".
func lost(s float64) string {
	switch {
	case s < 60:
		return fmt.Sprintf("%.0f s", s)
	case s < 3600:
		return fmt.Sprintf("%.0f min", s/60)
	}
	return fmt.Sprintf("%.1f h", s/3600)
}

func bySize(s float64) string {
	if s >= doctorWarnS {
		return alerts.Warn
	}
	return sevInfo
}

func bySizeOf(bytes int64) string {
	if bytes >= 10<<30 {
		return alerts.Warn
	}
	return sevInfo
}

// percent is a share of 1, never rounded to a 0 or 100 it is not.
func percent(x float64) string {
	switch p := math.Round(100 * x); {
	case p == 0 && x > 0:
		return "<1%"
	case p == 100 && x < 1:
		return ">99%"
	default:
		return fmt.Sprintf("%.0f%%", p)
	}
}

func count(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
