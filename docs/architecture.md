# Architecture

Silo is one Go module with one binary, `cmd/silo`, and a set of packages under `internal/`. The standard library
does almost everything; the only dependencies are `github.com/charlievieth/fastwalk` (parallel directory walk) and
`go.yaml.in/yaml/v4` (config). The web app in `web/` is SolidJS and has no other runtime dependency; its built files are
committed and embedded, so building Silo needs Go only. Docker is read through the Engine API (pinned to v1.44) on its unix socket.

## Data flow

```mermaid
flowchart LR
  subgraph host["CI host (agent)"]
    scan["silo scan<br/>every 15 min"] --> snap[("snapshots<br/>/var/lib/silo/local")]
    snap --> plan["plan"]
    plan --> apply["silo apply --yes<br/>every 5 min"]
    apply --> disk[("caches, Docker")]
    job["CI job"] -->|"silo memo / silo db / gradle"| engine["silo db serve<br/>(optional)"]
  end
  scan -->|"push snapshot (host token)"| server
  server -->|"GET config (host token)"| scan
  job -->|"memo, build cache (job token)"| server
  subgraph pool["Pool server"]
    server["silo serve"] --> store[("DATA/host/snapshots<br/>memo, build cache")]
    fleet["fleet.yaml"] --> server
    server --> pages["web app,<br/>alerts"]
  end
  server -->|"verify job token"| gitlab["GitLab"]
  server -->|"alert webhooks"| chat["chat"]
```

An agent host has no daemon: systemd timers start `silo scan`, `silo apply --yes` and, every minute, `silo pulse`. The optional `silo db serve`
is the only long-running agent process. The pool server is `silo serve`.

1. `scan` collects disks, directory caches (a parallel walk with an I/O pressure back-off and a wall-time budget),
   Docker items, the runner journal's finished jobs, the last apply records and the warm database status into one
   snapshot, and writes it to the state directory. With `--server` it first fetches its config and afterwards pushes
   the snapshot.
2. `plan` ranks the candidates of a snapshot and picks what a disk below its headroom needs.
3. `apply` re-measures the picked directories, re-checks them against what runs now, and deletes through the
   sandbox. It then sweeps databases, rebuilds the Gradle read-only cache and pre-warms images when idle.
4. `pulse` reads the runner journal and the kernel's counters, and records and pushes the running jobs, the jobs that
   ended and the load of the minute. It shares no lock with a scan, which may take minutes; jobs it found first stay
   pending until a saved snapshot carries them.
5. The server stores snapshots per host, computes the pages and alerts from them (`insight`, `report`, `alerts`),
   sends alert webhooks, and serves per-host config from `fleet.yaml`.

## Packages

| package | role |
| --- | --- |
| `cmd/silo` | the command line: flag parsing and wiring of the packages below |
| `internal/scan` | collects a snapshot: mounts, directory walks, Docker (Engine API, CLI fallback), runner journal |
| `internal/state` | the on-disk snapshot store: retention tiers, gzip, compaction |
| `internal/plan` | ranks cleanup candidates and builds a plan; no I/O |
| `internal/apply` | acts on a plan: re-check, delete, policy shared with the pages, sandbox roots |
| `internal/config` | the `silo.yaml` structs, validation, defaults, and the narrowing rules of config trust |
| `internal/fleet` | merges `fleet.yaml` (defaults, groups, hosts) into one config per host |
| `internal/agentcfg` | how a host gets its effective config: server, last good copy, local file |
| `internal/pool` | the HTTP server: intake, auth, config, installer, pages, memo and build cache routes |
| `internal/hosts` | the server's register of joined hosts and their hashed tokens |
| `internal/push` | sending snapshots (with the backlog) and joining |
| `internal/insight` | everything a host page needs from a snapshot and its history |
| `internal/report` | what every page shows, as plain structs: JSON for the web app, a script-free HTML file and text for `silo report` |
| `internal/webui` | the built web app, embedded, and its content security policy |
| `web/` | the sources of the web app (SolidJS, TypeScript, Vite) |
| `internal/forecast` | growth rates and days until full |
| `internal/budget` | per-owner totals against budgets |
| `internal/alerts` | alert conditions, routing to webhooks, delivery state |
| `internal/topo` | hosts that share hardware: guest disks, backing hosts, shared I/O pressure |
| `internal/jobs` | reads finished jobs, and how long they waited, from the gitlab-runner journal |
| `internal/load` | samples of CPU, memory and pressure from `/proc`, the programs behind them, and their day files |
| `internal/pulse` | what a host reports every minute: running jobs and load |
| `internal/ci` | the CI views: pipelines, why a job waited, queues, job times per pool, warmth, duplicate caches |
| `internal/memo` | `silo memo`: key building, the client, the server store, job-token verification |
| `internal/db` | `silo db`: the engine manager, leases, templates, spares, the lease client |
| `internal/buildcache` | the content-addressed build cache store and the Gradle HTTP adapter |
| `internal/gradlehome` | Gradle home layout, unit eviction, the init script, the read-only dependency cache |
| `internal/prewarm` | when and how apply pulls missing base images |
| `internal/lock` | serialises scan and apply on one host |
| `internal/units`, `internal/version` | size parsing and formatting; the stamped build version |
| `deploy/` | `install.sh`, `uninstall.sh`, `rollout.sh`, the systemd units; embedded in the binary so the server can hand them out |

## Design choices

- **Measure, plan and delete are separate and the deleting part is small.** Everything that ranks or displays is
  pure and shared between `plan`, `apply` and the pages (one policy), so the page cannot promise what apply would
  refuse.
- **The local file is the allow-list.** Central config can narrow what may be deleted, never widen it.
- **No database.** The server's state is files: gzipped snapshots, `hosts.json`, memo records, build cache blobs.
  Everything is written by temp file and rename.
- **Failing open for CI.** A memo lookup that cannot be answered runs the step; a build cache read that cannot be
  answered is a miss; a lease that cannot be served fails the job's setup loudly instead of silently.
- **Time comes from the server.** Staleness is measured from the server's receive time.

## Tests

`go test ./...` runs unit tests and tests against fake Docker and GitLab servers. Two tests guard the docs: a
reflect walk over the config structs fails when a key is missing from [configuration.md](configuration.md), and a
check fails when a flag defined in `cmd/silo` is missing from [cli.md](cli.md). `go test ./internal/report -run
TestWriteSamples -update` regenerates `docs/samples/host.html` from synthetic fixtures. The Docker
engine test for `silo db` runs with `SILO_DOCKER_TESTS=1` and needs Docker.
