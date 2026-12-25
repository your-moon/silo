package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/db"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

// cmdDB is `silo db serve|lease|release|status|sweep`.
func cmdDB(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: silo db serve|lease|release|status|sweep (see silo help)")
	}
	switch args[0] {
	case "serve":
		return cmdDBServe(args[1:])
	case "lease":
		return cmdDBLease(args[1:])
	case "release":
		return cmdDBRelease(args[1:])
	case "status":
		return cmdDBStatus(args[1:])
	case "sweep":
		return cmdDBSweep(args[1:])
	}
	return fmt.Errorf("silo db: unknown command %q", args[0])
}

func cmdDBServe(args []string) error {
	var c common
	fs := flag.NewFlagSet("db serve", flag.ExitOnError)
	c.flags(fs)
	sock := fs.String("socket", "", "unix socket to listen on (default /run/silo/db.sock when /run/silo exists, else db.sock in the state dir)")
	group := fs.String("socket-group", "", "group that owns the socket (mode 0660): the users who may lease, e.g. silo-db; the daemon's user must be in it")
	sweep := fs.Duration("sweep-every", time.Minute, "how often leases past their TTL and idle templates are dropped")
	noBridge := fs.Bool("no-bridge", false, "publish the engine on 127.0.0.1 only (Docker Desktop has no bridge gateway to bind)")
	fs.Parse(args)
	cfg, store, err := c.load()
	if err != nil {
		return err
	}
	set, err := cfg.PostgresOrDefault()
	if err != nil {
		return err
	}
	path := *sock
	if path == "" {
		path = "/run/silo/db.sock"
		if st, err := os.Stat("/run/silo"); err != nil || !st.IsDir() {
			path = filepath.Join(store.Dir, "db.sock")
		}
	}
	eng := db.NewDockerEngine(scan.SocketPath(), set, filepath.Join(store.Dir, "db-postgres.pass"))
	eng.NoBridge = *noBridge
	sink := &db.FileSink{Dir: store.Dir}
	m := db.NewManager(eng, db.Settings{Image: set.Image, TmpfsBytes: set.TmpfsBytes, MaxTemplates: set.MaxTemplates, MaxLeases: set.MaxLeases, Spares: &set.Spares}, sink)
	l, err := db.Listen(path, *group)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tplLimit := fmt.Sprintf("up to %d templates", set.MaxTemplates)
	if set.MaxTemplates <= 0 {
		tplLimit = "RAM-limited templates"
	}
	fmt.Fprintf(os.Stderr, "silo db serve: %s on %s, tmpfs %s, %s and %d leases, %d spare(s) per template\n", set.Image, path, units.Human(set.TmpfsBytes), tplLimit, set.MaxLeases, set.Spares)
	return (&db.Server{M: m, Log: os.Stderr}).Serve(ctx, l, *sweep)
}

func dbClient(sock string) *db.Client {
	if sock == "" {
		sock = db.DefaultSocket()
	}
	return db.NewClient(sock)
}

func cmdDBLease(args []string) error {
	fs := flag.NewFlagSet("db lease", flag.ExitOnError)
	engine := fs.String("engine", "postgres", "database engine (postgres)")
	migrations := fs.String("migrations", "", "directory with the migrations; every file under it is part of the template key")
	migrate := fs.String("migrate", "", "command that migrates an empty database, run with DATABASE_URL set; part of the template key")
	var keyFiles listFlag
	fs.Var(&keyFiles, "key-files", "glob of further tracked files that are part of the key (repeatable)")
	ttl := fs.Duration("ttl", 2*time.Hour, "drop the lease after this long even if nobody releases it")
	perPackage := fs.Int("per-package", 1, "lease N databases (DATABASE_URL_1..N), one per parallel test package")
	host := fs.String("host", "", "address of the engine as the job sees it (default $SILO_DB_HOST, else 127.0.0.1, or the docker bridge gateway inside a container)")
	sock := fs.String("socket", "", "the daemon's socket (default $SILO_DB_SOCKET, /run/silo/db.sock)")
	dir := fs.String("dir", ".", "the job's work tree")
	fs.Parse(args)
	return db.RunLease(context.Background(), db.LeaseOptions{Engine: *engine, Migrations: *migrations, Migrate: *migrate, KeyFiles: keyFiles,
		TTL: *ttl, PerPackage: *perPackage, Host: *host, Dir: *dir, Client: dbClient(*sock)})
}

func cmdDBRelease(args []string) error {
	fs := flag.NewFlagSet("db release", flag.ExitOnError)
	lease := fs.String("lease", "", "lease names, comma separated (default $SILO_DB_LEASE, else every lease of $CI_JOB_ID)")
	sock := fs.String("socket", "", "the daemon's socket")
	fs.Parse(args)
	return db.RunRelease(context.Background(), dbClient(*sock), *lease, nil, os.Stderr)
}

func cmdDBStatus(args []string) error {
	fs := flag.NewFlagSet("db status", flag.ExitOnError)
	sock := fs.String("socket", "", "the daemon's socket")
	fs.Parse(args)
	st, err := dbClient(*sock).Status(context.Background())
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(st)
}

func cmdDBSweep(args []string) error {
	fs := flag.NewFlagSet("db sweep", flag.ExitOnError)
	sock := fs.String("socket", "", "the daemon's socket")
	fs.Parse(args)
	rep, err := dbClient(*sock).Sweep(context.Background())
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(rep)
}

// sweepDB is the apply cycle's part of the database engine: leases past their TTL and idle templates go.
// Best effort: a host without the daemon has no socket and nothing to do, a daemon that does not answer
// is said once and never fails the cleanup.
func sweepDB(cfg *config.Config) {
	sock := db.DefaultSocket()
	if _, err := os.Stat(sock); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rep, err := db.NewClient(sock).Sweep(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "silo: db sweep:", err)
		return
	}
	if n := len(rep.ExpiredLeases) + len(rep.EvictedTemplate) + len(rep.ExpiredBuilds) + len(rep.Orphans); n > 0 {
		fmt.Printf("db: dropped %d expired lease(s), %d idle template(s), %d stale build(s)\n", len(rep.ExpiredLeases), len(rep.EvictedTemplate), len(rep.ExpiredBuilds)+len(rep.Orphans))
	}
}
