# Changelog

All notable changes to this project are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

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
