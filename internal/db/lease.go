package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/memo"
)

// LeaseOptions is one `silo db lease`.
type LeaseOptions struct {
	Engine     string // postgres
	Migrations string // directory whose files are part of the key
	Migrate    string // command that migrates an empty database; it sees DATABASE_URL, TEST_POSTGRES_DSN, PG*
	KeyFiles   []string
	TTL        time.Duration
	PerPackage int
	Host       string // how the job reaches the engine; default 127.0.0.1, or the docker bridge gateway inside a container
	Dir        string // the job's work tree; default "."

	Client *Client
	Getenv func(string) string
	Stdout io.Writer // only `export` lines: the caller evals it
	Stderr io.Writer // the timings and the migrate command's output

	// Seams for tests.
	RunMigrate func(ctx context.Context, cmd string, env []string, out io.Writer) error
	Files      func(ctx context.Context, dir, migrations string, keyFiles []string) ([]memo.FileID, error)
	Now        func() time.Time
}

func (o *LeaseOptions) defaults() {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.RunMigrate == nil {
		o.RunMigrate = shellMigrate
	}
	if o.Files == nil {
		o.Files = GatherFiles
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Dir == "" {
		o.Dir = "."
	}
	if o.Engine == "" {
		o.Engine = "postgres"
	}
	if o.PerPackage <= 0 {
		o.PerPackage = 1
	}
	if o.Host == "" {
		o.Host = o.Getenv("SILO_DB_HOST")
	}
	if o.Host == "" {
		o.Host = EngineHost(inContainer(), readRoute())
	}
}

func shellMigrate(ctx context.Context, cmd string, env []string, out io.Writer) error {
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.Env = append(os.Environ(), env...)
	c.Stdout, c.Stderr = out, out // stdout of the lease is eval'd: the migration's output goes to stderr
	return c.Run()
}

func inContainer() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil
}

func readRoute() string {
	b, _ := os.ReadFile("/proc/net/route")
	return string(b)
}

// EngineHost is where a job finds the engine: 127.0.0.1 on the host itself (shell runner), the docker bridge
// gateway (the container's default route) inside a docker-executor container.
func EngineHost(inDocker bool, procNetRoute string) string {
	if !inDocker {
		return "127.0.0.1"
	}
	if gw := DefaultGateway(procNetRoute); gw != "" {
		return gw
	}
	return "127.0.0.1"
}

// DefaultGateway reads the default route's gateway out of /proc/net/route (little-endian hex), "" if none.
func DefaultGateway(route string) string {
	for _, line := range strings.Split(route, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		n, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || n == 0 {
			continue
		}
		return net.IPv4(byte(n), byte(n>>8), byte(n>>16), byte(n>>24)).String()
	}
	return ""
}

// DSN is the connection URL of one database.
func DSN(host string, port int, password, db string) string {
	return "postgres://postgres:" + url.QueryEscape(password) + "@" + net.JoinHostPort(host, strconv.Itoa(port)) + "/" + db + "?sslmode=disable"
}

func envFor(host string, e EngineWire, db string) []string {
	dsn := DSN(host, e.Port, e.Password, db)
	return []string{"DATABASE_URL=" + dsn, "TEST_POSTGRES_DSN=" + dsn, "PGHOST=" + host, "PGPORT=" + strconv.Itoa(e.Port),
		"PGUSER=postgres", "PGPASSWORD=" + e.Password, "PGDATABASE=" + db, "PGSSLMODE=disable"}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// RunLease runs `silo db lease`: it keys the migrations, asks the daemon for a copy of the template (building it
// first with the job's own migrate command when there is none) and writes the `export` lines.
func RunLease(ctx context.Context, o LeaseOptions) error {
	o.defaults()
	if o.Engine != "postgres" {
		return fmt.Errorf("engine %q: only postgres is supported", o.Engine)
	}
	if o.Migrations == "" || o.Migrate == "" {
		return errors.New("silo db lease needs --migrations DIR and --migrate 'CMD'")
	}
	if o.Client == nil {
		o.Client = NewClient(DefaultSocket())
	}
	start := o.Now()
	files, err := o.Files(ctx, o.Dir, o.Migrations, o.KeyFiles)
	if err != nil {
		return err
	}
	// No image digest in the client's key: the daemon binds it to its own image (FullKey) when it answers.
	ckey := Key(KeyInputs{Engine: o.Engine, Migrate: o.Migrate, Files: files})
	holder := o.Getenv("CI_JOB_ID")
	if holder == "" {
		holder = "pid-" + strconv.Itoa(os.Getpid())
	}
	res, err := o.Client.Lease(ctx, LeaseWire{Key: ckey, Project: o.Getenv("CI_PROJECT_PATH"), Holder: holder, TTLSeconds: o.TTL.Seconds(), N: o.PerPackage})
	if err != nil {
		return err
	}
	key := res.Key
	if key == "" {
		key = ckey
	}
	built := false
	if res.Ticket != nil {
		fmt.Fprintf(o.Stderr, "silo db: no template for key %s yet, running the migrations once\n", Key12(key))
		t0 := o.Now()
		merr := o.RunMigrate(ctx, o.Migrate, envFor(o.Host, res.Engine, res.Ticket.DB), o.Stderr)
		ms := o.Now().Sub(t0).Milliseconds()
		fin, ferr := o.Client.Finish(ctx, res.Ticket.ID, FinishWire{OK: merr == nil, BuildMS: ms})
		if merr != nil {
			return fmt.Errorf("the migrate command failed, no template was kept: %w", merr)
		}
		if ferr != nil {
			return ferr
		}
		res, built = fin, true
	}
	if len(res.Leases) == 0 {
		return errors.New("the daemon returned no lease")
	}
	took := o.Now().Sub(start)
	if built {
		fmt.Fprintf(o.Stderr, "silo db: built template in %s, migrations ran once (key %s); %d lease(s), copy %d ms\n", took.Round(time.Millisecond), Key12(key), len(res.Leases), res.CopyMS)
	} else {
		w := ""
		if res.WaitedMS > 0 {
			w = fmt.Sprintf(", after waiting %d ms for another job's build", res.WaitedMS)
		}
		fmt.Fprintf(o.Stderr, "silo db: lease from template in %d ms (key %s)%s\n", took.Milliseconds(), Key12(key), w)
	}
	var names []string
	for _, l := range res.Leases {
		names = append(names, l.DB)
	}
	out := func(k, v string) { fmt.Fprintf(o.Stdout, "export %s=%s\n", k, shellQuote(v)) }
	for _, kv := range envFor(o.Host, res.Engine, names[0]) {
		k, v, _ := strings.Cut(kv, "=")
		out(k, v)
	}
	if len(names) > 1 {
		for i, n := range names {
			dsn := DSN(o.Host, res.Engine.Port, res.Engine.Password, n)
			out("DATABASE_URL_"+strconv.Itoa(i+1), dsn)
			out("TEST_POSTGRES_DSN_"+strconv.Itoa(i+1), dsn)
		}
	}
	out("SILO_DB_LEASE", strings.Join(names, ","))
	out("SILO_DB_KEY", Key12(key))
	return nil
}

// RunRelease is `silo db release`: it drops the leases named in lease (comma separated; default $SILO_DB_LEASE),
// or, with none, every lease of this job ($CI_JOB_ID).
func RunRelease(ctx context.Context, c *Client, lease string, getenv func(string) string, stderr io.Writer) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	if lease == "" {
		lease = getenv("SILO_DB_LEASE")
	}
	in := ReleaseWire{Holder: getenv("CI_JOB_ID")}
	for _, n := range strings.Split(lease, ",") {
		if n = strings.TrimSpace(n); n != "" {
			in.Names = append(in.Names, n)
		}
	}
	if len(in.Names) == 0 && in.Holder == "" {
		fmt.Fprintln(stderr, "silo db: nothing to release (no --lease, no $SILO_DB_LEASE, no $CI_JOB_ID)")
		return nil
	}
	n, err := c.Release(ctx, in)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "silo db: released %d lease(s)\n", n)
	return nil
}
