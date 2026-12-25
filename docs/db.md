# silo db: warm throwaway databases

A database that has been migrated is a cache: regenerable, and fully determined by its migrations. `silo db` keeps
migrated databases warm on each CI host, so an integration test job gets one in milliseconds instead of booting
Postgres and running every migration first. It works for any project and any migration tool. Postgres is the only
engine today.

The same idea, a template database per hash of the migrations that is copied for each test run, is used by
[IntegreSQL](https://github.com/allaboutapps/integresql) and
[pgtestdb](https://github.com/peterldowns/pgtestdb). See the [README](../README.md#related-projects) for when to use
those instead.

## Using it in a job

The migrate command is yours; it runs only when no template exists for these migrations.

```sh
eval "$(silo db lease --engine postgres --migrations migrations --migrate 'goose -dir migrations postgres "$DATABASE_URL" up')"
go test -tags integration ./...
silo db release
```

`lease` prints `export` lines and nothing else on stdout (timings and the migrate output go to stderr):
`DATABASE_URL`, `TEST_POSTGRES_DSN`, `PGHOST PGPORT PGUSER PGPASSWORD PGDATABASE`, and `SILO_DB_LEASE` (what
`release` drops). It also prints how long it took: `lease from template in 38 ms` or `built template in 41s,
migrations ran once`. `--per-package N` leases N databases and adds `DATABASE_URL_1..N` and
`TEST_POSTGRES_DSN_1..N`, one per parallel test package.

## How it works

- Each host runs one engine: a Postgres container `silo-db-postgres` (image from the config, default `postgres:18`)
  on a tmpfs data directory with `fsync`, `synchronous_commit` and `full_page_writes` off. The data is a cache
  that is rebuilt on loss, so durability is a cost with no benefit. RAM is capped by the tmpfs (`tmpfs_size`,
  default 4GiB).
- `silo db serve` (unit `deploy/silo-db.service`, not installed by `install.sh`) starts and manages that container
  through the Docker Engine API and talks to Postgres with a small pure-Go client (simple query protocol,
  SCRAM-SHA-256; no psql). It serves leases on a unix socket.
- The key is the sha256 of the engine image's content digest, the migrate command, and the git object id of every
  file under `--migrations` plus any `--key-files GLOB` (a changed or untracked file is hashed by content, so a
  dirty tree never borrows the key of a clean one). The key needs a git work tree and fails otherwise: it never
  guesses. The template is the database `tpl_<first 12 hex of the key>`.
- A lease is `CREATE DATABASE lease_<key12>_<slot> TEMPLATE tpl_<key12> STRATEGY FILE_COPY`, a file-level copy that
  takes milliseconds for a migrated schema. With no template yet, the daemon gives the first caller an empty
  scratch database; that caller runs its own migrate command against it, and the daemon then renames it to the
  template, marks it `IS_TEMPLATE` with connections off and leases from it. Callers with the same key that arrive
  meanwhile wait for that one build. A migrate command that fails leaves no template, and the next waiting caller
  gets the build.
- Warm spares: after a lease (and after a build) the daemon makes copies in the background until the template has
  `spares` ready ones (default 2), but only if the template was used in the last 24 hours. A lease takes one with a
  rename (about 1 ms instead of the copy), so that many jobs that start together each get theirs at once, and so do
  the databases of one `--per-package` lease; the rest are copies. Then the refill starts again. Spares count against
  `max_leases` and the tmpfs mark (none is made above 90%). A lease that needs the room drops spares, other
  templates' first, and under RAM pressure spares go before any template. `spares: 0` makes none.
- Everything `silo db` knows is in the databases' own comments (`COMMENT ON DATABASE`): project, job id, build
  time, expiry, last lease. A restarted daemon reads it back.

## Why the DSN has no random part

The lease database is named after the template key and a slot number, `lease_<key12>_0`, not after a random id. Go
caches a test result keyed by the environment variables the test binary read, so a `DATABASE_URL` that changes
every run makes every run a cache miss. With the key in the name, the same migrations give the same `DATABASE_URL`
in every job on that host (the slot is the lowest free one), and `go test` serves a cached package result when its
code and the migrations did not change. The lease is always a fresh copy of the template, so a cached pass is a
pass against the same database contents. If the migrations change, the key and the name change.

## Combining with `silo memo`

`silo memo` skips a whole step whose inputs already passed; the stable DSN above lets Go skip packages inside a
step. They do not conflict. Put `silo memo --key-files 'migrations/**' --key-files '**/*.go' -- go test ...` around
the test command if the whole run can be skipped, and the lease inside the command it wraps.

## Who may lease, and how a job reaches the engine

The engine publishes its port on `127.0.0.1` and on the Docker bridge gateway, and nowhere else (never the LAN).
The lease socket is `/run/silo/db.sock`, mode 0660, group `docker` by default (`--socket-group`). The runner user
is usually in that group already and can already do anything to any container, so the group grants nothing new. A
new group would need the runner restarted to pick it up, which kills running jobs. Use another group if a host
wants a narrower circle, and check with `id` before relying on it. Access to the socket is the whole access
control: a client can lease, release and sweep, nothing more, and the database password is returned to whoever can
connect (it is the superuser of a throwaway engine on that host).

- Shell runner: the job runs `silo db` on the host; `DATABASE_URL` points at `127.0.0.1`.
- Docker-executor runner: mount the socket into the job container (`volumes = ["/run/silo/db.sock:/run/silo/db.sock"]`
  in the runner's `config.toml`) and make `silo` available in the job. Inside a container, `lease` detects
  `/.dockerenv` and uses the default gateway (the bridge) as the engine address; override with `--host` or
  `SILO_DB_HOST`.
- The engine is per host: lease and build happen on the host that runs the job, and there is no central server in
  the data path. A template built on one host is rebuilt once on another.

## Limits and eviction

```yaml
databases:
  postgres:
    image: postgres:18      # 15 or newer
    tmpfs_size: 4GiB        # RAM cap of the data directory
    max_templates: 64       # -1: no limit, only RAM evicts
    max_leases: 32          # live leases per host
    port: 54329             # on 127.0.0.1 and the bridge
    spares: 2               # ready copies per recently leased template, 0 to 8; each takes the RAM of its template
```

- Leases end by `silo db release` (or, with no name, every lease of `$CI_JOB_ID`), or at their TTL (`--ttl`, default
  2 hours, at most 24): the daemon sweeps every minute and `silo apply --yes` sweeps too.
- Templates are cache items of kind `db-template` (owner = the project that built them, size from
  `pg_database_size`, last use = last lease). Silo's own ranking picks the victims. It evicts when there are more
  templates than `max_templates` (the idlest go) or when RAM is above 90% of the tmpfs (until it is back to 75%).
  `max_templates: -1` leaves RAM as the only limit. A template built or leased in the last 2 minutes is never taken.
- The pool page has a "Warm databases" section per host: templates, live leases with their TTL left, and the hit
  rate with per-project copies and builds over 7 days. It is as fresh as the last `silo pulse` (a minute), or as
  the last scan on a host that sends none. A daemon that had not reported for 5 minutes by then, or an engine that
  does not answer, is flagged.

## Deploying

The installer does not touch it. On a host, as root, once: copy `deploy/silo-db.service` to
`/etc/systemd/system/`, add the `databases:` block if the defaults are not right, and run
`systemctl enable --now silo-db.service`. The first start pulls the image. `silo db status` shows what it holds. To
remove it: `systemctl disable --now silo-db.service; docker rm -f silo-db-postgres`.
