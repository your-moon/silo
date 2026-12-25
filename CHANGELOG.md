# Changelog

All notable changes to this project are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **`silo hook buildx-args`**: prints the LAN package proxies that answer (`SILO_GO_PROXY`, `SILO_NPM_PROXY`) as
  shell-quoted `--build-arg` flags for `docker build` and `docker buildx build`, whose `RUN` steps do not see what
  `silo hook env` exports. Needs neither `SILO_URL` nor `$CI_JOB_TOKEN`, prints nothing when no proxy answers within 1 s,
  and leaves out a proxy URL with credentials, as build arguments stay in the image history.
- **`--trimpath` (`SILO_GO_TRIMPATH=1`, off by default) on `silo hook env` and `silo hook docker-args`**: adds `-trimpath`
  to `GOFLAGS`, so that Go cache entries are shared between hosts and checkout directories. Opt-in, as it breaks tests
  that find their files with `runtime.Caller(0)`.
- **Safe GitLab pipeline auto-cancel (`auto_cancel:` in `fleet.yaml`, off by default)**: supports `off | observe | auto`
  modes to detect or cancel redundant same-commit push+MR and superseded MR pipelines while protecting default/release
  branches, merge trains, and deploy/migrate jobs (including child pipelines), with automatic 401/403/429 backoff,
  Prometheus metrics (`silo_autocancel_*`), and an `/insights` status & savings view (scoped by `ui_projects`).
- **LAN package proxy auto-wiring in `silo hook`**: `--go-proxy` (`SILO_GO_PROXY`, e.g. Athens with Go 1.25+ `|` fallback)
  and `--npm-proxy` (`SILO_NPM_PROXY`, e.g. Verdaccio with `YARN_UNSAFE_HTTP_WHITELIST` and automatic skip when a project
  pins its own registry) are probed in parallel (1 s fail-open) in both `silo hook env` and `silo hook docker-args`.
- **Cross-host backing-PSI admission gate**: `GET /api/v1/pressure` exposes each host's live CPU/memory/I/O PSI from its
  latest pulse (~0.4 ms), and `silo wait-io --server URL --peer HOST` lets VM runners wait when their hypervisor host is
  under pressure (failing open on any error or timeout).
- **Self-bounding build cache & per-project cache view**: `build_cache.max_size` enforces an automatic LRU trim to 85% of
  the cap; `/api/v1/cache-stats` and `/caches` ("By project") break down entries, size, and hit rate per project and
  branch namespace (scoped by `ui_projects`).
- **Multi-spare warm databases (`databases.postgres.spares`, default `2`)**: pre-creates multiple instant-rename spares
  per template so concurrent jobs and `--per-package` leases get sub-millisecond database copies without serializing.
- **60-second emergency low-disk watchdog in `silo pulse`**: `--emergency-free-pct` and `--emergency-cmd` detect fast-filling
  disks within a minute, record `low_disk` in the pulse, and trigger an early cleanup command with a 3-minute cooldown.
- **`silo doctor`** (`--server`, `--json`, `--strict`, `--top`): reads a pool server and outputs a prioritized
  plain-English diagnosis of host health (`min_free` vs `warn_pct` traps, version drift), fast-lane queue candidates
  with copyable GitLab CI `tags:`, duplicate pipelines, flaky jobs, recent slowdowns, and cache/storage opportunities.
- **`silo hook docker-args`**: prints shell-quoted `docker run` flags (`-v`, `-e`) so shell-runner jobs invoking
  containers inherit Go, Gradle, `sccache`, and Turborepo remote caching without printing `$CI_JOB_TOKEN`.
- **`silo gocacheprog --stats`** (`SILO_GO_CACHE_STATS=1`): emits a structured JSON cache hit/miss/upload summary on
  exit; `PUT /go/cache/action/{aid}` uploads action and output in a single request with cross-branch output dedup,
  4,096-entry upload queue, and 16 upload workers.
- **Per-project build cache metrics** (`silo_buildcache_project_{hits_total,misses_total,bytes}`) and
  **`GET /api/v1/cache-stats` + `silo serve --cache-stats-from URL`** so split read-only UI servers display live
  build cache and memo numbers from the main pool server (still scoped by `ui_projects`).
- **Actionable UI 2.1**: copy-paste GitLab CI `tags:` and `workflow: rules`/`interruptible` snippets on `/insights`,
  instant project/job search (`/` shortcut, `?q=`) and `Only slowed or flaky` filter (`?only=issues`) on `/jobs`,
  and a collapsible runner/project setup guide with hit-rate highlighting on `/caches`.
- **Insights page (`/insights` and `/api/v1/ui/insights`)**: ranks the week's CI waste — queue waits and short jobs
  that belong on a fast runner, flaky retries (same commit + job name failing then passing), overlapping pipelines on
  the same commit, cleared and cold caches, and unattributed `unknown`-owner disk items with copy-paste `owners:`
  rules for `fleet.yaml`.
- **Job times by job name and slowdown detection** on `/jobs`: expands each project into per-job-name p50/p90, flake
  counts, and a "Slowed down recently" banner when the last 48 hours regress over the earlier baseline.
- **Live UI updates (`/api/v1/ui/events`)**: Server-Sent Events push a lightweight signal whenever snapshots, pulses,
  or GitLab waiting queues change, falling back to 15 s polling when disconnected.
- **`silo memo --out PATH` (with `--max-out-size`)**: packs declared build outputs into a deterministic gzipped tar
  after a pass, uploads to branch-isolated artifact storage (capped per project), verifies SHA-256 on hit, and
  atomically restores outputs (failing open to running the command on any error).
- **Universal polyglot build cache**: Turborepo (`/v8/artifacts/{hash}`), Rust/C++ `sccache` WebDAV (`/sccache/{path...}`,
  including `PROPFIND`/`MKCOL`), and HTTP CAS (`/cas/{key}`, `/ac/{key}`), sharing project and branch isolation,
  single-file transparent on-disk gzip compression (`SILOGZ1`) with zero-recompression passthrough, and single-roundtrip
  `GET /go/cache/action/{aid}` for `silo gocacheprog`.
- **`silo hook env` and `silo hook post-build`**: zero-touch runner integration from `pre_build_script` /
  `post_build_script` that auto-configures `GOCACHEPROG`, Gradle init/RO cache, `sccache` (probing server availability
  first), and Turborepo without printing `$CI_JOB_TOKEN`, and releases `silo db` leases on job exit.
- **`silo wait-io --max-cpu-psi` and `--max-mem-psi`**: extends the fail-open PSI admission gate to CPU and memory
  pressure alongside I/O.
- `ui_projects` in `fleet.yaml`: the web app names only the listed groups and projects. Other teams' jobs still show as
  taken slots, without a name.
- With a GitLab token the first page lists which jobs wait, a row per pipeline, and what each waits for: a free slot on
  a named server, or a runner that does not exist ("No runner takes jobs tagged light. This will never start."). Silo
  asks GitLab about every project the token sees that had activity in the last 48 hours.
- `silo serve --gitlab-token-file`: with a read-only GitLab token (`read_api`) the pipelines of one merge request, and
  the one after its merge, are one line under its title, with branch, job names and the result GitLab gives. A commit
  that ran in two pipelines at the same time is named, with the slot time the copies took.
- An open pipeline names who started it (with a GitLab token), the pipelines that were ahead of it in line and the ones
  that waited behind it, each with its title and how long.
- The app has a design of its own. Pipelines says in one line whether a job would start now and lists one plain line per
  change; the reason, who was ahead and the server's load open from there. The week of waiting is on Queue, and the last
  hour of every runner slot on Servers.
- Why a job waited: opening a pipeline shows the jobs that held the host's slots meanwhile, a row per slot, how many
  got one first, and whether the host's `concurrent` or the runner's `limit` was the reason. Running pipelines are listed
  with their time so far.
- What every server is doing: the running jobs, CPU, memory, CPU and disk pressure and the busiest programs, for the
  last hour, day or week, on the Servers page, on top of Pipelines, and on the time axis of every pipeline. It comes
  from the new `silo pulse`, run every minute by `silo-pulse.timer`. **On hosts that already run Silo, run the install
  command again** (`rollout.sh` replaces the binary only).
- A web app on the pool server that says why CI is slow. **Pipelines** splits each pipeline into
  waiting and running time, names the largest reason and draws its jobs on a time axis;
  **Queue** shows at what hours jobs wait for each runner, and whose. The wait is read from the `gitlab-runner` journal (`time_in_queue_seconds`), so jobs recorded by
  an older agent have none. Light and dark, and usable on a phone.
- `GET /metrics` on `silo serve`: zero-dependency Prometheus text-format (0.0.4) metrics covering hosts, scan age,
  alerts, PSI I/O pressure, disk usage/headroom/growth/days-to-full, owner budgets, remote build cache counters,
  `silo memo` hits/savings, and warm database status.
- Automatic branch-scoped build cache isolation: when GitLab reports a job's ref/pipeline source and the project's
  default branch, non-default branches and merge-request pipelines write build cache entries to `p<id>_branch` while
  falling back to `p<id>` on reads, preventing untrusted branches from poisoning the default branch's cache.
- `silo gocacheprog`: Go 1.24+ `GOCACHEPROG` helper and `/go/cache/{key}` HTTP build cache protocol on the pool
  server, letting Go runners share one content-addressed, project-isolated build and test cache over HTTP without
  shared filesystems (`--read-only` / `SILO_GO_CACHE_READONLY=1` supported for untrusted branches), with worker-sized
  HTTP connection pooling and transparent gzip wire compression.

### Changed

- **Server performance**: `silo serve` now updates host snapshot history incrementally in O(1) on live push,
  singleflights cold host loads and view rebuilds, serves `/healthz` non-blocking, caches encoded UI responses
  (`/jobs`, `/insights`, `/queue`, `/caches`, `/hosts`) per 60 s / event-driven `fleetView` (~1.5 µs repeat latency),
  and scopes SSE updates by topic (`gen`, `waiting`, `gitlab`) so 25 s queue polls only refresh waiting jobs.
- Disk warning alerts (`disk-warn`) now explain when the configured `disks.min_free` reserve sits below the warning
  threshold so cleanup has not acted yet.
- `databases.postgres.max_templates` now defaults to `64` (was `8`), and `-1` disables the count cap so eviction is
  driven purely by tmpfs RAM headroom.
- `silo pulse` now carries the host's latest `silo db` status every minute, and `silo serve` prefers it over the
  15-minute scan copy.
- Cleanup keeps warm cache. A disk below its reserve gets it back from anything it may evict, as before, but the margin
  on top (a quarter of the reserve, at least 5 GiB) now comes only from data nobody used for a day. Before, a disk
  2 GiB short could lose every Go build file older than two hours, and the next jobs compiled from nothing.
- The pool's pages are now an app that needs JavaScript. `/` is Pipelines; the list of hosts moved to `/hosts`, with
  its filters at `/hosts?group=NAME&q=text`. `silo report` is still one file without a script.
- `silo serve` now locks snapshot writes and compactions per host instead of behind one global mutex, and applies
  per-route read/write deadlines (60 s for API/HTML routes, 5 min for `/gradle/cache/`, `/go/cache/` and
  `/download/silo`) so large artifact transfers are not cut off at 60 s.
- `buildcache.Store` updates entry and byte totals incrementally on `Put` and reconciles external evictions every
  10 minutes instead of walking the entire cache tree every 30 seconds.

### Fixed

- Healthy `silo db serve` daemons are no longer falsely flagged stale for 10 of every 15 minutes when `db-status.json`
  comes from a 15-minute scan snapshot.
- Dedicated mounts that hold only measure-only shared services (such as a separate BuildKit partition) no longer cause
  perpetual `apply-below` alerts or block `prewarm` on other healthy disks.
- A template could be left without its ready copy when the leases were near `max_leases`: right after a lease the
  refill sometimes still counted the copy just handed out as one being made.
- A canceled job no longer counts as failed.
- A host whose `silo` user may not read the runner journal looked like one without jobs: with `-o json` `journalctl`
  prints no hint. The scan now says so again.
- Failed CI jobs were never recorded: the runner logs them as `WARNING: Job failed` (or `ERROR:`), and only lines
  starting with `Job failed` were read. Job counts, failure counts and pipelines now include them.
- `silo apply` recorded a run as `evicted` when it deleted everything it was allowed to and the disk was still
  below its reserve, or when `--max-delete` / sandbox / re-check skips left a disk short. Such a run is now
  `below` (the warning state on the host page) and raises an `apply-below` alert (with `apply-error` for
  failed checks), so an unmanaged cache or capped cleanup is surfaced before the disk fills.
- A glob cache entry no longer turns a plain file or a symlink next to the cache directories into an item. Apply
  can only empty a plain directory, so such a match (cargo's `.crates.toml` or `.global-cache` beside `registry/`)
  failed every run.
- The pool server no longer treats its own `DATA/memo` (or nested build cache) directory as a host with "no
  readable scan", and refuses snapshots claiming the reserved host name `memo`.
- `silo memo` lookups with a `Silo-Project-Id` header now miss immediately when `gitlab_url` is unset or the
  token is already in the refused cache, instead of returning cached records before verification.
- `evict: children` now respects `--protect-recent` for direct-child symlinks instead of treating their age as
  zero, and `evict: files` stops promptly when its context is cancelled.
- `buildcache.Store.Stats` refreshes disk usage in the background after the first walk so dashboard requests do
  not stall on large build cache trees.
- `silo db`: `Drop` now attempts `DROP DATABASE IF EXISTS ... WITH (FORCE)` before clearing `IS_TEMPLATE`,
  preventing an infinite `EOF` sweep loop on Postgres 15+ when an interrupted drop leaves an invalid database
  (where `ALTER DATABASE` terminates the backend with `FATAL: cannot alter invalid database`).
- `deploy/silo-apply.service` uses `IOSchedulingClass=best-effort` (priority 6) instead of `idle` so cleanup does
  not starve under sustained CI I/O; `deploy/silo-serve.service` raises `MemoryMax` to 512M; `deploy/rollout.sh`
  also restarts `silo-db.service` when active.

## [0.1.0] - Unreleased (the release day is set when the tag is pushed)

First public release. Silo has run on a small fleet of self-hosted GitLab runner hosts before this release.

### Added

- `silo scan`, `plan`, `report`, `alerts`: measure disks, directory caches, Docker images, volumes and BuildKit
  cache; plan cleanup by idle time per cost to refill with a per-disk headroom; one-page HTML reports; alerts for
  disk fill, forecasts, budgets and stale scans.
- `silo apply`: cleanup of `clean: true` caches (whole, by child, by file, by git checkout, by Gradle home unit) and
  regenerable Docker data, with observe and paused modes, a size cap per run and a systemd sandbox.
- `silo serve`, `join`, `push`, `hosts`, `config show`: the pool server with a fleet page, per-host pages,
  per-host config merged from `fleet.yaml`, host tokens, enrollment, alert webhooks and runner pool comparisons of
  job times.
- `silo memo`: skip a CI step whose exact inputs already passed, with records verified against GitLab job tokens.
- `silo db`: warm throwaway Postgres databases from a template per hash of the migrations.
- Remote build cache store with a Gradle HTTP adapter; `silo gradle init` and `seed-ro`.
- `deploy/`: `install.sh`, `uninstall.sh`, `rollout.sh` and systemd units.
- Configuration keys `registry_hosts` and `gitlab_url`, so no registry or GitLab address is built in.
- Documentation under `docs/`, with sample pages rendered from synthetic fixtures, and tests that fail when a
  config key or a command flag is not documented.

[Unreleased]: https://github.com/your-moon/silo/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/your-moon/silo/releases/tag/v0.1.0
