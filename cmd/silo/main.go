package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/agentcfg"
	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/apply"
	"github.com/your-moon/silo/internal/budget"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/fleet"
	"github.com/your-moon/silo/internal/hosts"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/lock"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/pool"
	"github.com/your-moon/silo/internal/push"
	"github.com/your-moon/silo/internal/report"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
	"github.com/your-moon/silo/internal/version"
)

const usage = `silo: cache manager for self-hosted CI disks. scan, plan, report, alerts and serve never delete anything.

  silo scan   [--config FILE] [--state-dir DIR] [--json] [--top N] [--keep-days 90] [--server URL --token-file FILE | --push URL --token-file FILE]
  silo pulse  [--json] [--state-dir DIR] [--server URL --token-file FILE] [--emergency-free-pct PCT [--emergency-cmd CMD]]  every minute: running CI jobs, load, and low-disk guard
  silo plan   [--target-used PCT] [--budgets] [--disk MOUNT] [--protect-recent 2h] [--include-unknown] [--config FILE] [--state-dir DIR]
  silo report [--out FILE.html] [--target-used PCT] [--config FILE] [--state-dir DIR]
  silo alerts [--config FILE] [--state-dir DIR | --data POOLDIR] [--json]     exit 1 if any crit; webhooks are sent by the server (fleet.yaml alerts.routes)
  silo doctor --server URL [--json] [--strict] [--top N]                     what to fix first, read from a pool server; --strict: exit 1 if any crit
  silo push   --to URL --token-file FILE [--state-dir DIR]
  silo serve  --listen ADDR [--listen ADDR] --data DIR [--token-file LEGACYFILE] [--no-legacy-token] [--enroll-token-file FILE] [--fleet FILE] [--gitlab-token-file FILE] [--cache-stats-from URL] [--binary FILE] [--config FILE] [--keep-days 14]
  silo apply  [--plan-from latest] [--target-used PCT] [--budgets] [--max-delete 50GiB] [--yes] [--server URL --token-file FILE] [--config FILE] [--state-dir DIR]
                 dry run unless --yes; empties clean: true caches and removes only regenerable Docker data; runs from silo-apply.timer
                 mode (from the config) observe: only logs "would evict"; paused: exits at once
  silo apply  --print-roots [--server URL --token-file FILE] [--config FILE]   the directories apply may write, one per line (install.sh puts them in the unit)
  silo gradle init [GRADLE_USER_HOME] | seed-ro --from GLOB... --to DIR                      # see Gradle
  silo gocacheprog [--dir DIR] [--server URL] [--read-only] [--stats]                         # Go 1.24+ GOCACHEPROG remote build cache
  silo hook   env [--dir DIR] [--server URL] [--read-only] [--go-proxy URL] [--npm-proxy URL] [--trimpath] | docker-args | buildx-args [--dir DIR] [--go-proxy URL] [--npm-proxy URL] | post-build  # for a runner's pre_build_script and post_build_script, and a job's docker run and docker build
  silo wait-io [--threshold PCT] [--metric full|some] [--max-cpu-psi PCT] [--max-mem-psi PCT] [--server URL --peer HOST] [--timeout DUR] [--poll DUR] [--quiet]  # wait until PSI drops (fail-open)
  silo memo   [--name N] [--key-files GLOB]... [--key-env VAR]... [--key-image IMAGE]... [--out PATH]... [--max-out-size SIZE] [--server URL] -- CMD ARGS...
                 in a CI job: skips CMD when this project already passed it on exactly these inputs (restoring --out if set); any doubt runs CMD
  silo db serve   [--socket PATH] [--socket-group GROUP] [--config FILE] [--state-dir DIR] [--sweep-every 1m] [--no-bridge]
                 the host's warm database engine: a Postgres on tmpfs (databases.postgres in the config), leased over a unix socket
  silo db lease   --migrations DIR --migrate 'CMD' [--engine postgres] [--key-files GLOB]... [--ttl 2h] [--per-package N] [--host H]
                 in a CI job: prints export lines (eval them) for a throwaway database that is a copy of the migrated template
  silo db release [--lease NAMES]    drop this job's leases (default: $SILO_DB_LEASE, else every lease of $CI_JOB_ID)
  silo db status | sweep             what the engine holds / drop expired leases and idle templates now
  silo join   --server URL --token-file FILE [--name HOST] [--force]            enroll token in $SILO_ENROLL_TOKEN; stores this host's own token
  silo hosts  list | revoke NAME   [--data DIR]                                 on the server, as the silo user (sudo -u silo)
  silo config show HOST [--fleet /etc/silo/fleet.yaml]                       the merged config a host would fetch
  silo version
`

var errAlertsCrit = errors.New("critical alerts")

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "scan":
		err = cmdScan(os.Args[2:])
	case "pulse":
		err = cmdPulse(os.Args[2:])
	case "plan":
		err = cmdPlan(os.Args[2:])
	case "report":
		err = cmdReport(os.Args[2:])
	case "alerts":
		err = cmdAlerts(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:], os.Stdout)
	case "push":
		err = cmdPush(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "apply":
		err = cmdApply(os.Args[2:])
	case "memo":
		err = cmdMemo(os.Args[2:])
	case "db":
		err = cmdDB(os.Args[2:])
	case "gradle":
		err = cmdGradle(os.Args[2:])
	case "gocacheprog":
		err = cmdGoCacheProg(os.Args[2:])
	case "hook":
		cmdHook(os.Args[2:], os.Stdout, os.Stderr)
	case "wait-io":
		err = cmdWaitIO(os.Args[2:])
	case "join":
		err = cmdJoin(os.Args[2:])
	case "hosts":
		err = cmdHosts(os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "version", "--version":
		fmt.Println(version.Version)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if errors.Is(err, errAlertsCrit) {
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "silo:", err)
		os.Exit(1)
	}
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

type common struct {
	cfgPath  string
	stateDir string
}

func (c *common) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.cfgPath, "config", "", "config file (silo.yaml); defaults are used when empty")
	fs.StringVar(&c.stateDir, "state-dir", "", "snapshot directory (default /var/lib/silo if writable, else ~/.local/state/silo)")
}

func (c *common) load() (*config.Config, state.Store, error) {
	cfg := config.Default()
	if c.cfgPath != "" {
		var err error
		if cfg, err = config.Load(c.cfgPath); err != nil {
			return nil, state.Store{}, err
		}
	}
	dir := c.stateDir
	if dir == "" {
		dir = state.DefaultDir()
	}
	return cfg, state.Store{Dir: dir}, nil
}

// agentFlags are the options that make a run fetch its config from the pool server.
type agentFlags struct {
	server    string
	tokenFile string
}

func (a *agentFlags) flags(fs *flag.FlagSet) {
	fs.StringVar(&a.server, "server", "", "pool server URL: fetch this host's config from it at the start (falls back to the last good copy, then --config) and, for scan, push to it")
	fs.StringVar(&a.tokenFile, "token-file", "", "file holding this host's token (with --server or --push)")
}

// loadAgent is load with the central config: the server's merged config, else
// the last good copy in the state dir, else the local file.
func (c *common) loadAgent(a agentFlags, persist bool) (*config.Config, state.Store, *agentcfg.Result, error) {
	dir := c.stateDir
	if dir == "" {
		dir = state.DefaultDir()
	}
	if a.server != "" && a.tokenFile == "" {
		return nil, state.Store{}, nil, fmt.Errorf("--server needs --token-file")
	}
	res, err := agentcfg.Resolve(context.Background(), agentcfg.Options{Server: a.server, TokenFile: a.tokenFile,
		LocalPath: c.cfgPath, StateDir: dir, Persist: persist, PSI: scan.IOPressure})
	if err != nil {
		return nil, state.Store{}, nil, err
	}
	if res.Err != "" {
		fmt.Fprintln(os.Stderr, "silo:", res.Err, "(using the", res.Source, "config)")
	} else if res.Note != "" {
		fmt.Fprintln(os.Stderr, "silo: central config not used:", res.Note, "(using the", res.Source, "config)")
	}
	for _, n := range res.Ignored {
		fmt.Fprintln(os.Stderr, "silo: server config would widen what apply may delete, ignored:", n)
	}
	return res.Cfg, state.Store{Dir: dir}, res, nil
}

func cmdScan(args []string) error {
	var c common
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	c.flags(fs)
	asJSON := fs.Bool("json", false, "print the snapshot as JSON")
	top := fs.Int("top", 25, "rows per disk (0 = all)")
	keepDays := fs.Int("keep-days", 90, "delete local snapshots older than this many days (the newest is always kept); all kept for 7 days, then one per hour until 14 days, then one per day")
	pushURL := fs.String("push", "", "after the scan, send the snapshot to this pool server URL (no central config; --server does both)")
	var ag agentFlags
	ag.flags(fs)
	fs.Parse(args)
	if *pushURL != "" && ag.tokenFile == "" {
		return fmt.Errorf("--push needs --token-file")
	}
	if ag.server != "" && *pushURL == "" {
		*pushURL = ag.server
	}
	tokenFile := &ag.tokenFile
	cfg, store, cres, err := c.loadAgent(ag, true)
	if err != nil {
		return err
	}
	lk, err := lock.Acquire(store.Dir, lock.DefaultWait, time.Second)
	if errors.Is(err, lock.ErrBusy) {
		fmt.Println("another silo scan or apply still holds the lock after 2 minutes; skipping this scan")
		return nil
	}
	if err != nil {
		return err
	}
	defer lk.Release()
	history, err := store.Load(time.Now().Add(-state.HistoryWindow))
	if err != nil {
		return err
	}
	snap, err := scan.Run(context.Background(), scan.Options{Config: cfg, History: history, Pressure: cres.PressureFunc(scan.IOPressure)})
	if err != nil {
		return err
	}
	collectJobs(snap, store)
	snap.Runner = scan.ReadRunnerConfig(scan.RunnerConfigFile)
	snap.LastApply = scan.ReadLastApply(store.Dir)
	snap.LastCheck = scan.ReadLastCheck(store.Dir)
	snap.Evictions = scan.ReadEvictions(store.Dir, time.Now())
	snap.Prewarm = scan.ReadPrewarm(store.Dir, time.Now())
	snap.DB = scan.ReadDBStatus(store.Dir)
	snap.Agent = &scan.Agent{Version: version.Version, ConfigSHA: cres.SHA, ConfigSource: cres.Source, Mode: cfg.EffectiveMode(),
		ConfigNote: cres.Note, ConfigError: cres.Err, SandboxProblems: scan.ReadSandbox(store.Dir), ConfigIgnored: cres.Ignored}
	if err := store.Save(snap); err != nil {
		return fmt.Errorf("saving snapshot: %w", err)
	}
	if err := (jobs.Store{Dir: store.Dir}).Delivered(snap.Jobs); err != nil {
		fmt.Fprintln(os.Stderr, "silo: job record:", err) // they go out again with the next snapshot, which counts none twice
	}
	if *keepDays > 0 {
		for _, err := range store.Compact(time.Now(), time.Duration(*keepDays)*24*time.Hour).Failed {
			fmt.Fprintln(os.Stderr, "silo: compacting snapshots:", err)
		}
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(snap); err != nil {
			return err
		}
	} else {
		report.ScanText(os.Stdout, report.NewView(snap, history), *top)
		report.OwnersText(os.Stdout, budget.Check(budget.Totals(snap), cfg.Budgets))
	}
	if *pushURL != "" {
		return pushSnapshot(*pushURL, *tokenFile, store)
	}
	return nil
}

// collectJobs adds the jobs the gitlab-runner journal gained since the last scan to the snapshot and to this
// host's own record (30 d). A journal that cannot be read is said on the snapshot, never fatal to the scan.
func collectJobs(snap *scan.Snapshot, store state.Store) {
	res, err := jobs.Store{Dir: store.Dir}.Collect(context.Background(), nil, snap.Time)
	if err != nil {
		snap.JobsNote = "job record: " + err.Error()
		return
	}
	snap.Jobs, snap.JobsNote = res.Pending, res.Note
}

// pushSnapshot sends the snapshots the server has not got yet, oldest first
// (see push.Backlog). The local files stay whatever happens.
func pushSnapshot(url, tokenFile string, store state.Store) error {
	tok, err := push.ReadToken(tokenFile)
	if err != nil {
		return fmt.Errorf("push: %w (the local snapshot is saved)", err)
	}
	c := &push.Client{URL: url, Token: tok}
	res, err := push.Backlog(context.Background(), c, store, push.MaxBacklog)
	for _, e := range res.Skipped {
		fmt.Fprintln(os.Stderr, "silo: push: skipped", e)
	}
	if res.Sent > 0 {
		fmt.Fprintf(os.Stderr, "pushed %d snapshot(s) to %s\n", res.Sent, url)
	}
	if err != nil {
		return fmt.Errorf("push: %w (the local snapshots are saved; %d waiting for the next run)", err, res.Left)
	}
	if res.Left > 0 {
		fmt.Fprintf(os.Stderr, "silo: push: %d more snapshot(s) wait for the next run (at most %d per run)\n", res.Left, push.MaxBacklog)
	}
	return nil
}

func cmdPlan(args []string) error {
	var c common
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	c.flags(fs)
	target := fs.Float64("target-used", 0, "optional hard cap: also plan for disks above this used% (default off: the headroom rule decides)")
	disk := fs.String("disk", "", "only this mount point")
	recent := fs.Duration("protect-recent", 2*time.Hour, "never propose items written/created within this time")
	unknown := fs.Bool("include-unknown", false, "allow items whose owner is unknown")
	budgets := fs.Bool("budgets", false, "also propose the over-budget owners' own least recently used items")
	fs.Parse(args)
	if *target < 0 || *target >= 100 {
		return fmt.Errorf("--target-used must be 0 (off) or between 0 and 100")
	}
	cfg, store, err := c.load()
	if err != nil {
		return err
	}
	snap, _, err := store.Latest()
	if err != nil {
		return err
	}
	var sandbox []string
	if snap.Agent != nil {
		sandbox = apply.SandboxRoots(snap.Agent.SandboxProblems)
	}
	o := apply.NewPolicy(cfg, sandbox).Options(plan.Options{Headrooms: plan.Headrooms(cfg, snap.Disks),
		TargetPct: *target, Disk: *disk, ProtectRecent: *recent, IncludeUnknown: *unknown, Now: snap.Time})
	if *budgets {
		o.Budgets = cfg.Budgets
	}
	p := plan.Build(snap, o)
	fmt.Printf("plan from the scan of %s on %s (read-only)\n", snap.Time.Local().Format("2006-01-02 15:04"), snap.Host)
	report.PlanText(os.Stdout, p, snap.Time)
	return nil
}

func cmdReport(args []string) error {
	var c common
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	c.flags(fs)
	out := fs.String("out", "silo-report.html", "output file")
	target := fs.Float64("target-used", 0, "optional hard cap used% for the plan section (default off: headroom decides)")
	fs.Parse(args)
	cfg, store, err := c.load()
	if err != nil {
		return err
	}
	h, err := insight.Load(store, cfg, time.Now(), *target)
	if err != nil {
		return err
	}
	v := report.View{Snap: h.Snap, Prev: h.Prev, Week: h.Week}
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := report.HTML(f, v, h.Plan, *target, report.Opts{Insight: h}); err != nil {
		return err
	}
	fmt.Println("wrote", *out)
	return nil
}

func cmdAlerts(args []string) error {
	var c common
	fs := flag.NewFlagSet("alerts", flag.ExitOnError)
	c.flags(fs)
	data := fs.String("data", "", "pool data dir: check every host in it instead of the local state dir")
	notify := fs.Bool("notify", false, "removed: the server sends webhooks (fleet.yaml alerts.routes)")
	asJSON := fs.Bool("json", false, "print alerts as JSON")
	fs.Parse(args)
	if *notify {
		return fmt.Errorf("--notify is gone: agents only compute alerts. Put routes in the server's fleet.yaml (alerts: {routes: [{match: {group: ci}, webhook: URL}]})")
	}
	cfg, store, err := c.load()
	if err != nil {
		return err
	}
	stores := []state.Store{store}
	if *data != "" {
		stores = nil
		ents, _ := os.ReadDir(*data)
		for _, e := range ents {
			if e.IsDir() && pool.ValidHost(e.Name()) {
				stores = append(stores, state.Store{Dir: filepath.Join(*data, e.Name())})
			}
		}
	}
	var all []alerts.Alert
	for _, st := range stores {
		h, err := insight.Load(st, cfg, time.Now(), pool.PlanTarget)
		if err != nil {
			return err
		}
		all = append(all, h.Alerts...)
	}
	if *asJSON {
		out := all
		if out == nil {
			out = []alerts.Alert{}
		}
		json.NewEncoder(os.Stdout).Encode(out)
	} else {
		for _, a := range all {
			fmt.Printf("%-4s %s: %s\n", strings.ToUpper(a.Level), a.Host, a.Message)
		}
		if len(all) == 0 {
			fmt.Println("no alerts")
		}
	}
	if alerts.HasCrit(all) {
		return errAlertsCrit
	}
	return nil
}

func cmdPush(args []string) error {
	var c common
	fs := flag.NewFlagSet("push", flag.ExitOnError)
	c.flags(fs)
	to := fs.String("to", "", "pool server URL, e.g. http://192.0.2.10:4180 (required)")
	tokenFile := fs.String("token-file", "", "file holding the pool token (required)")
	fs.Parse(args)
	if *to == "" || *tokenFile == "" {
		return fmt.Errorf("push needs --to and --token-file")
	}
	_, store, err := c.load()
	if err != nil {
		return err
	}
	return pushSnapshot(*to, *tokenFile, store)
}

func cmdServe(args []string) error {
	var c common
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	c.flags(fs)
	var listens listFlag
	fs.Var(&listens, "listen", "address to listen on, repeatable (e.g. 192.0.2.10:4180)")
	data := fs.String("data", "", "directory holding one sub-directory of snapshots per host (required)")
	tokenFile := fs.String("token-file", "", "file holding the legacy shared push token: accepted for hosts that have not joined (optional)")
	noLegacy := fs.Bool("no-legacy-token", false, "refuse the shared token even for hosts that have not joined")
	enrollFile := fs.String("enroll-token-file", "", "file holding the enroll token that lets a host join (GET /install.sh, POST /api/v1/join)")
	fleetFile := fs.String("fleet", "", "fleet.yaml: central config per host, reloaded when the file changes")
	binary := fs.String("binary", "", "file served at /download/silo (default this executable, linux/amd64 servers only)")
	gitlabToken := fs.String("gitlab-token-file", "", "file holding a GitLab token with the read_api scope: pipelines then show their merge request, branch, job names and real result (optional)")
	cacheStatsFrom := fs.String("cache-stats-from", "", "upstream pool server URL to read /api/v1/cache-stats from when this server has no local build cache or memo store")
	keepDays := fs.Int("keep-days", 14, "snapshots kept per host (at least one always)")
	fs.Parse(args)
	if len(listens) == 0 || *data == "" {
		return fmt.Errorf("serve needs --listen and --data")
	}
	if *tokenFile == "" && *enrollFile == "" {
		return fmt.Errorf("serve needs --enroll-token-file (hosts join) or --token-file (legacy shared token)")
	}
	cfg, _, err := c.load()
	if err != nil {
		return err
	}
	var tok string
	if *tokenFile != "" && !*noLegacy {
		if tok, err = push.ReadToken(*tokenFile); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(*data, 0o755); err != nil {
		return err
	}
	srv := pool.New(*data, tok, cfg)
	srv.NoLegacy = *noLegacy
	srv.EnrollTokenFile, srv.FleetPath, srv.BinaryPath, srv.CacheStatsFrom = *enrollFile, *fleetFile, *binary, *cacheStatsFrom
	if srv.FleetPath != "" {
		if _, msg := srv.Fleet(); msg != "" {
			return fmt.Errorf("%s", msg)
		}
	}
	if *gitlabToken != "" {
		if _, err := push.ReadToken(*gitlabToken); err != nil {
			return err
		}
		srv.AskGitLab(func() (string, error) { return push.ReadToken(*gitlabToken) })
	}
	srv.Keep = time.Duration(*keepDays) * 24 * time.Hour
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "silo %s serving %s on %s\n", version.Version, *data, strings.Join(listens, ", "))
	return srv.Serve(ctx, listens)
}

const enrollEnv = "SILO_ENROLL_TOKEN"

// cmdJoin asks the pool server for this host's own token. The enroll token is
// read from the environment, never from argv (ps shows argv), and the new token
// is written to --token-file and never printed.
func cmdJoin(args []string) error {
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	server := fs.String("server", "", "pool server URL, e.g. http://192.0.2.10:4180 (required)")
	tokenFile := fs.String("token-file", "/etc/silo/token", "where to store this host's token")
	name := fs.String("name", "", "host name (default the machine's hostname, which is what the scan reports)")
	force := fs.Bool("force", false, "join again under a name that already joined: rotates its token")
	fs.Parse(args)
	if *server == "" {
		return fmt.Errorf("join needs --server")
	}
	enroll := strings.TrimSpace(os.Getenv(enrollEnv))
	if enroll == "" {
		return fmt.Errorf("join needs the enroll token in $%s", enrollEnv)
	}
	host := *name
	if host == "" {
		var err error
		if host, err = os.Hostname(); err != nil {
			return err
		}
	}
	tok, err := push.Join(context.Background(), *server, enroll, host, *force, nil)
	if err != nil {
		return err
	}
	if err := push.WriteToken(*tokenFile, tok); err != nil {
		return fmt.Errorf("the server enrolled %s but the token could not be saved to %s: %w (join again with --force)", host, *tokenFile, err)
	}
	fmt.Printf("joined %s; token saved to %s\n", host, *tokenFile)
	return nil
}

const defaultPoolData = "/var/lib/silo/pool"

func cmdHosts(args []string) error {
	if len(args) == 0 || (args[0] != "list" && args[0] != "revoke" && args[0] != "delete") {
		return fmt.Errorf("usage: silo hosts list | revoke NAME | delete NAME [--data DIR]\n" +
			"  revoke NAME  the host's token stops working; the host cannot join again, not even with --force\n" +
			"  delete NAME  remove the host from hosts.json (its data stays): this is how a revoked host is cleared,\n" +
			"               after which it may join again with the enroll token")
	}
	fs := flag.NewFlagSet("hosts", flag.ExitOnError)
	data := fs.String("data", defaultPoolData, "the server's data dir (holds hosts.json)")
	sub := args[0]
	rest := args[1:]
	var nameArg string
	if sub == "revoke" || sub == "delete" {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return fmt.Errorf("usage: silo hosts %s NAME [--data DIR]", sub)
		}
		nameArg, rest = rest[0], rest[1:]
	}
	fs.Parse(rest)
	st := hosts.NewStore(filepath.Join(*data, "hosts.json"))
	if sub == "delete" {
		if err := st.Delete(nameArg); err != nil {
			return err
		}
		fmt.Printf("deleted %s from hosts.json: its token no longer works and the name may join again (its data stays)\n", nameArg)
		return nil
	}
	if sub == "revoke" {
		if err := st.Revoke(nameArg); err != nil {
			return err
		}
		fmt.Printf("revoked %s: its token no longer works (the server notices at once; its data stays)\n", nameArg)
		return nil
	}
	hs, err := st.List()
	if err != nil {
		return err
	}
	joined := map[string]bool{}
	fmt.Printf("%-28s %-8s %-17s %s\n", "HOST", "STATE", "JOINED", "LAST SEEN")
	ts := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Local().Format("2006-01-02 15:04")
	}
	for _, h := range hs {
		joined[h.Name] = true
		state := "ok"
		if h.Revoked {
			state = "revoked"
		}
		fmt.Printf("%-28s %-8s %-17s %s\n", h.Name, state, ts(h.JoinedAt), ts(h.LastSeen))
	}
	ents, _ := os.ReadDir(*data)
	for _, e := range ents { // pushes with the shared token and has not joined
		if e.IsDir() && pool.ValidHost(e.Name()) && !joined[e.Name()] {
			last := (state.Store{Dir: filepath.Join(*data, e.Name())}).Newest()
			fmt.Printf("%-28s %-8s %-17s %s\n", e.Name(), "legacy", "-", ts(last))
		}
	}
	return nil
}

func cmdConfig(args []string) error {
	if len(args) < 2 || args[0] != "show" {
		return fmt.Errorf("usage: silo config show HOST [--fleet FILE]")
	}
	fs := flag.NewFlagSet("config show", flag.ExitOnError)
	fleetFile := fs.String("fleet", "/etc/silo/fleet.yaml", "the fleet file")
	host := args[1]
	if strings.HasPrefix(host, "-") {
		return fmt.Errorf("usage: silo config show HOST [--fleet FILE]")
	}
	fs.Parse(args[2:])
	fl, err := fleet.Load(*fleetFile)
	if err != nil {
		return err
	}
	res, err := fl.Resolve(host)
	if err != nil {
		return err
	}
	os.Stdout.Write(res.YAML)
	note := fmt.Sprintf("# host %s sha256 %s", host, res.SHA256)
	if res.Listed {
		note += fmt.Sprintf(" groups %v", res.Groups)
	} else {
		note += " NOT LISTED in fleet.yaml: defaults with mode observe"
	}
	fmt.Fprintln(os.Stderr, note)
	return nil
}
