# Command reference

`silo` is one static binary. `silo help` prints the usage. `scan`, `plan`, `report`, `alerts` and `serve` never
delete anything; only `silo apply --yes` does, and only what [configuration](configuration.md) allows.

Flags shared by `scan`, `plan`, `report`, `alerts`, `apply` and `serve`:

| flag | default | meaning |
| --- | --- | --- |
| `--config FILE` | none (built-in defaults) | The `silo.yaml` to read. |
| `--state-dir DIR` | `/var/lib/silo` if writable, else `~/.local/state/silo` | Where snapshots and records are kept. |

Flags that make a run take its config from the pool server (`scan`, `apply`):

| flag | meaning |
| --- | --- |
| `--server URL` | Fetch this host's config from the pool server at the start (2 second timeout; falls back to the last good copy in the state dir, then to `--config`). For `scan` it also pushes the snapshot there. |
| `--token-file FILE` | File holding this host's token. Required with `--server`. |

Sizes take `GiB`, `MiB` and so on; durations are Go durations.

## Measuring and planning

### `silo scan`

Measures every real mount, the directory caches in the config and Docker (images, volumes, build cache), and
appends one JSON snapshot to the state directory. Docker is read through the Engine API on its unix socket, so
sizes are exact; if the socket is not readable it falls back to the `docker` CLI, whose sizes are rounded to
three digits, and says so.

| flag | default | meaning |
| --- | --- | --- |
| `--json` | off | Print the snapshot as JSON. |
| `--top N` | `25` | Rows per disk (`0` = all). |
| `--keep-days N` | `90` | Delete local snapshots older than this (the newest is always kept). All are kept for 7 days, then one per hour until 14 days, then one per day. |
| `--push URL` | none | After the scan, send the snapshot to this pool server (no central config; `--server` does both). Needs `--token-file`. |

### `silo pulse`

Records what a scan is too slow for, in some milliseconds: the CI jobs running now, the average CPU, memory and
pressure since the pulse before (kept 8 days in `load/` of the state directory), which programs used the CPU,
and the status `silo db serve` last wrote. `silo-pulse.timer` runs it every minute. With `--server` (or `--push`)
and `--token-file` it sends them to the pool server; a server from before this command is left alone. Needs the
`systemd-journal` group and no other privilege.

| flag | default | meaning |
| --- | --- | --- |
| `--json` | off | Print what was recorded as JSON. |
| `--emergency-free-pct PCT` | `0` (off) | A disk with less than this percentage free is an emergency: the pulse carries its mount in `low_disk` and logs `emergency_low_disk`. |
| `--emergency-cmd CMD` | none | Shell command to start in an emergency, at most once in 3 minutes however long the disk stays low. Needs `--emergency-free-pct`. |

`silo apply` comes round every 5 minutes, and a runaway build can fill a disk in less. With both flags the pulse
notices within a minute and starts the cleanup early. It measures the disks of the newest scan again, so there must
have been one. A command that fails is logged, with the end of its output, and the pulse is sent all the same. The
command ends with the pulse, after 50 seconds at the latest, so let it start a unit instead of doing the work. It
cannot do the work under `silo-pulse.service` anyway: it runs as the `silo` user, who may delete nothing there.

```ini
# systemctl edit silo-pulse.service
[Service]
ExecStart=
ExecStart=/usr/local/bin/silo pulse --state-dir /var/lib/silo/local --emergency-free-pct 5 --emergency-cmd "systemctl start --no-block silo-apply.service" $SILO_SCAN_ARGS
# Only if /home is a disk of its own: the unit hides it from the pulse otherwise.
ProtectHome=read-only
```

The `silo` user needs leave to start that unit:

```js
// /etc/polkit-1/rules.d/50-silo-apply.rules
polkit.addRule(function (action, subject) {
  if (action.id == "org.freedesktop.systemd1.manage-units" && action.lookup("unit") == "silo-apply.service" &&
      action.lookup("verb") == "start" && subject.user == "silo") return polkit.Result.YES;
});
```

### `silo plan`

Reads the latest scan and, for each disk below its headroom, picks the least valuable bytes until the disk is
back above it. Prints what it would remove and why; it executes nothing.

| flag | default | meaning |
| --- | --- | --- |
| `--target-used PCT` | off | Also plan for disks above this used percentage (a hard cap; the headroom rule is the normal trigger). |
| `--budgets` | off | Also propose the least recently used items of owners over an enforced budget. |
| `--disk MOUNT` | all | Only this mount point. |
| `--protect-recent DUR` | `2h` | Never propose items written or used within this time. |
| `--include-unknown` | off | Allow items whose owner is unknown. |

### `silo report`

Writes one self-contained HTML page (no external assets, dark and light) from the latest scan and history.

| flag | default | meaning |
| --- | --- | --- |
| `--out FILE` | `silo-report.html` | Output file. |
| `--target-used PCT` | off | Hard cap used percentage for the plan section. |

### `silo alerts`

Computes the alerts: a disk at or above the warn or critical percentage, fewer days until full than
`alerts.days_full`, an owner over an enforced budget, a stale or partial scan. Exit status 1 if any alert is
critical. It sends nothing; webhooks are sent by the pool server.

| flag | default | meaning |
| --- | --- | --- |
| `--data DIR` | none | Pool data directory: check every host in it instead of the local state directory. |
| `--json` | off | Print alerts as JSON. |
| `--notify` | removed | Refuses to run and says why; routes live in `fleet.yaml` (`alerts.routes`). |

## Cleanup

### `silo apply`

A dry run unless `--yes`. Re-checks the planned items, then empties `clean: true` caches (by the entry's `evict`
mode) and removes regenerable Docker data. It acts on a disk only when free space is below the disk's headroom.
Mode `observe` (from the config) only logs `would evict`; mode `paused` exits at once. `silo-apply.timer` runs
`silo apply --yes` every 5 minutes.

| flag | default | meaning |
| --- | --- | --- |
| `--yes` | off | Actually delete. Without it, a dry run. |
| `--plan-from latest` | `latest` | Which plan to act on; `latest` (built from the newest scan) is the only value. |
| `--target-used PCT` | off | Also act when a disk is above this used percentage. |
| `--budgets` | off | Also act on the own items of owners over a budget marked `enforce: true`. |
| `--protect-recent DUR` | `2h` | Never remove items written or used within this time. |
| `--include-unknown` | off | Allow items whose owner is unknown. |
| `--max-delete SIZE` | `50GiB` | A real maximum on the planned reclaim of one run: an item bigger than what is left of it is skipped and reported `over --max-delete`. |
| `--print-roots` | off | Print the directories apply may write (the parents of `clean: true` entries, plus the `gradle_ro_cache.to` directory), one per line, and exit. `install.sh` writes them into the unit's `ReadWritePaths`. |

On a `--yes` run in mode `auto`, apply also sweeps expired database leases and idle templates (`silo db sweep`)
and, when `gradle_ro_cache` is set, rebuilds the read-only Gradle dependency cache (at most daily, only when a
home changed). Every run writes `last-check.json`; a run that deleted or failed at something also writes
`last-apply.json`. See [concepts](concepts.md#cleanup-records).

## Pool server

### `silo serve`

The pool server: intake of snapshots, the dashboard, per-host config, the `silo memo` and build cache stores.
See [deployment](deployment.md#the-pool-server).

| flag | default | meaning |
| --- | --- | --- |
| `--listen ADDR` | none | Address to listen on, repeatable (`192.0.2.10:4180`). Required. |
| `--data DIR` | none | Directory holding one sub-directory of snapshots per host. Required. |
| `--enroll-token-file FILE` | none | The enroll token that lets a host join (`GET /install.sh`, `POST /api/v1/join`). |
| `--token-file FILE` | none | The legacy shared push token, accepted for hosts that have not joined. Either this or `--enroll-token-file` is required. |
| `--gitlab-token-file FILE` | none | A GitLab token (`read_api` for read-only and `auto_cancel.mode: observe`; `api` only if `auto_cancel.mode: auto` is enabled in `fleet.yaml`), sent only to `gitlab_url` of `fleet.yaml` and only over https. With it the Pipelines page puts the pipelines of a merge request together and shows its title, its branch, who started it, the job names and the result GitLab gives, and the first page lists the jobs that wait. Read again before every round of questions, so it can be replaced in place. |
| `--no-legacy-token` | off | Refuse the shared token even for hosts that have not joined. |
| `--fleet FILE` | none | `fleet.yaml`: central config per host, reloaded when the file changes. |
| `--cache-stats-from URL` | none | Upstream pool server URL (`GET /api/v1/cache-stats`, polled every 30 s) so a read-only UI server shows the main server's build cache and memo stats (filtered through its own `ui_projects`). |
| `--binary FILE` | this executable | File served at `/download/silo` (linux/amd64 servers only by default). |
| `--keep-days N` | `14` | Snapshots kept per host (at least one always). |

### `silo doctor`

Reads a pool server and says in plain English what to fix first: unhealthy hosts (also a disk that warns while
`min_free` is too small for cleanup to act, and hosts on different versions), waits for a busy runner and the short
jobs that belong on a fast one, commits that ran twice, flaky jobs, jobs that got slower, and caches and disk. Each
finding has its size, over the server's last 7 days, and what to change, with the YAML to paste where there is some.
It needs no token, reads four of the server's JSON endpoints at once (10 second timeout) and changes nothing.

An endpoint that does not answer is listed under "Not checked" and the rest is still diagnosed. When none answers,
the command fails with exit status 1.

| flag | default | meaning |
| --- | --- | --- |
| `--server URL` | `$SILO_URL` | Pool server URL. Required if the variable is not set. |
| `--json` | off | Print every finding as a JSON array of `Severity` (`crit`, `warn` or `info`), `Category` (`unchecked`, `health`, `queue`, `pipelines`, `slowdowns` or `storage`), `Title`, `Detail`, `Action`, `ImpactS` (seconds lost) and `ImpactBytes`. |
| `--strict` | off | Exit status 1 if any finding is `crit`. An endpoint that did not answer is a `warn`. |
| `--top N` | `5` | Findings per category in the text output (`0` = all). `--json` always has all. |

### `silo push`

Sends the newest local snapshots to a pool server (a failed push never touches them; the next one sends the
backlog).

| flag | default | meaning |
| --- | --- | --- |
| `--to URL` | none | Pool server URL, for example `http://192.0.2.10:4180`. Required. |
| `--token-file FILE` | none | File holding the token. Required. |

### `silo join`

Enrolls this host: sends the enroll token (from `$SILO_ENROLL_TOKEN`, never an argument) and the host name to the
server and stores the host's own token.

| flag | default | meaning |
| --- | --- | --- |
| `--server URL` | none | Pool server URL. Required. |
| `--token-file FILE` | `/etc/silo/token` | Where to store this host's token. |
| `--name HOST` | the machine's host name | Name to join under; it must be what the scan reports. |
| `--force` | off | Join again under a name that already joined: rotates its token. Refused for a revoked host. |

### `silo hosts list | revoke NAME | delete NAME`

Run on the server as the `silo` user (`sudo -u silo silo hosts list`). `list` shows joined hosts (state, joined,
last seen) and hosts that still push with the shared token (`legacy`). `revoke NAME` stops that host's token at
once: its pushes and config fetches get 403, its data stays, and it cannot re-join. `delete NAME` removes the
host from the list (its data stays), after which it can join again.

| flag | default | meaning |
| --- | --- | --- |
| `--data DIR` | `/var/lib/silo/pool` | The server's data directory (holds `hosts.json`). |

### `silo config show HOST`

Prints the merged config a host would fetch, and on stderr its sha256, its groups, and whether the host is listed.

| flag | default | meaning |
| --- | --- | --- |
| `--fleet FILE` | `/etc/silo/fleet.yaml` | The fleet file. |

## In CI jobs

### `silo memo [flags] -- CMD ARGS...`

Skips CMD when this project already ran it to success on exactly these inputs; any doubt runs it. Exits with the
command's exit code. With `--out` a hit also puts back what CMD made. See [memo.md](memo.md).

| flag | default | meaning |
| --- | --- | --- |
| `--name N` | `$CI_JOB_NAME` | The step's name; part of the key. |
| `--key-files GLOB` | the whole tree | Glob of tracked files that are part of the key. Repeatable. |
| `--key-env VAR` | none | Environment variable whose value is part of the key. Repeatable. |
| `--key-image IMAGE` | none | Image whose local digest is part of the key. Repeatable. |
| `--out PATH` | none | File or directory CMD makes, relative to the repository top: stored on a pass, restored on a hit. Part of the key. Repeatable. See [memo.md](memo.md#outputs). |
| `--max-out-size SIZE` | `256MiB` | Do not store or restore outputs larger than this, before or after compression. At most `512MiB`, the server's limit. |
| `--server URL` | `$SILO_URL` | Pool server URL. |

Environment: `SILO_MEMO=off` runs the command and neither looks up nor records; `SILO_MEMO=refresh` runs it and
records again even on a hit.

### `silo db`

Warm throwaway databases. See [db.md](db.md). `serve` runs on the host (as a service); the others run in jobs.

`silo db serve` is the host's engine:

| flag | default | meaning |
| --- | --- | --- |
| `--socket PATH` | `/run/silo/db.sock` if `/run/silo` exists, else `db.sock` in the state directory | Unix socket to listen on. |
| `--socket-group GROUP` | none | Group that owns the socket (mode 0660): the users who may lease. The daemon's user must be in it. |
| `--sweep-every DUR` | `1m` | How often leases past their TTL and idle templates are dropped. |
| `--no-bridge` | off | Publish the engine on 127.0.0.1 only (Docker Desktop has no bridge gateway to bind). |

`silo db lease` prints `export` lines for a throwaway database that is a copy of the migrated template:

| flag | default | meaning |
| --- | --- | --- |
| `--migrations DIR` | none | Directory with the migrations; every file under it is part of the template key. |
| `--migrate 'CMD'` | none | Command that migrates an empty database, run with `DATABASE_URL` set; part of the key. |
| `--engine NAME` | `postgres` | Database engine (`postgres` is the only one). |
| `--key-files GLOB` | none | Further tracked files that are part of the key. Repeatable. |
| `--ttl DUR` | `2h` | Drop the lease after this long even if nobody releases it (at most 24h). |
| `--per-package N` | `1` | Lease N databases (`DATABASE_URL_1..N`), one per parallel test package. |
| `--host H` | `$SILO_DB_HOST`, else `127.0.0.1`, or the Docker bridge gateway inside a container | Address of the engine as the job sees it. |
| `--socket PATH` | `$SILO_DB_SOCKET`, else `/run/silo/db.sock` | The daemon's socket. |
| `--dir DIR` | `.` | The job's work tree. |

`silo db release [--lease NAMES] [--socket PATH]` drops this job's leases (default `$SILO_DB_LEASE`, else every
lease of `$CI_JOB_ID`). `silo db status [--socket PATH]` shows what the engine holds. `silo db sweep [--socket
PATH]` drops expired leases and idle templates now.

### `silo gradle`

`silo gradle init [GRADLE_USER_HOME]` writes `init.d/silo.gradle.kts` into a Gradle home (idempotent), so builds
use the pool's remote build cache. See [build-cache.md](build-cache.md).

`silo gradle seed-ro --from GLOB --to DIR` builds a read-only dependency cache:

| flag | default | meaning |
| --- | --- | --- |
| `--from GLOB` | none | Globs of Gradle user homes to read dependencies from. Repeatable. |
| `--to DIR` | none | Directory that gets `<timestamp>/modules-2` generations and a `current` symlink. |
| `--force` | off | Build even when no source home changed. |

### `silo gocacheprog`

Go 1.24+ `GOCACHEPROG` helper backed by the pool server's remote build cache (`/go/cache/`). Stores an L1
copy locally in `--dir` and fetches/uploads misses asynchronously against `--server` using `$CI_JOB_TOKEN` (fails
open to local compilation if the server is unreachable). See [build-cache.md](build-cache.md).

| flag | default | meaning |
| --- | --- | --- |
| `--dir DIR` | `$SILO_GO_CACHE_DIR`, else `$GOCACHE/silo-prog` or temp dir | Local L1 cache directory. |
| `--server URL` | `$SILO_URL` | Pool server URL (empty: local L1 only). |
| `--read-only` | `$SILO_GO_CACHE_READONLY` | Fetch remote hits without uploading new entries (for untrusted branches). |
| `--stats` | `$SILO_GO_CACHE_STATS` | Log one JSON line to stderr at the end: local and remote hits, misses, uploads, dropped uploads, bytes. |

### `silo hook`

Turns the pool server's caches on for every job of a runner, without a change to any project. See
[build-cache.md](build-cache.md#every-job-of-a-runner-silo-hook). All of them always exit 0: a job never fails
because of its cache. Stdout has only what the job evals; diagnostics are JSON lines on stderr and never hold the token.

`silo hook env` is for the runner's `pre_build_script`: `eval "$(/usr/local/bin/silo hook env)"`. It looks at the files
in the root of the work tree and prints the variables that point each tool it finds at the pool server. It prints
nothing without a server URL or a token, and it leaves a tool alone that the job has configured itself.

| flag | default | meaning |
| --- | --- | --- |
| `--dir DIR` | `$CI_PROJECT_DIR`, else `.` | The job's work tree. |
| `--server URL` | `$SILO_URL` | Pool server URL. |
| `--token TOKEN` | `$CI_JOB_TOKEN` | Job token, for sccache and Turborepo; Go and Gradle always read `$CI_JOB_TOKEN`. The default is printed as `"${CI_JOB_TOKEN}"`, never as its value; another token is printed as it is. |
| `--silo-bin PATH` | this executable | The `silo` the job runs as its `GOCACHEPROG`. One that does not exist is not exported, as Go would stop the build. |
| `--gradle-ro-cache DIR` | `/var/lib/silo/gradle-ro/current` if present | Read-only Gradle dependency cache, exported as `GRADLE_RO_DEP_CACHE` when the directory exists. |
| `--go-cache-dir DIR` | none | Sets `SILO_GO_CACHE_DIR`, the local cache directory of `silo gocacheprog`. |
| `--read-only` | off | Sets `SILO_GO_CACHE_READONLY=1`: read the Go cache without uploading. The other tools still upload. |
| `--go-proxy URL` | `$SILO_GO_PROXY` | Go module proxy on the LAN, such as Athens. With a `go.mod` and no `GOPROXY` of the job, sets `GOPROXY` to it when it answers, with `proxy.golang.org` and `direct` behind it. |
| `--npm-proxy URL` | `$SILO_NPM_PROXY` | npm registry proxy on the LAN, such as Verdaccio. With a `package.json` or a lock file of npm, pnpm, Yarn or Bun, sets `npm_config_registry`, `YARN_NPM_REGISTRY_SERVER` and `BUN_INSTALL_REGISTRY` to it when it answers. |
| `--trimpath` | `$SILO_GO_TRIMPATH`, else off | With a `go.mod`, adds `-trimpath` to `GOFLAGS`, so that hosts and checkout directories share Go cache entries. Other flags in `GOFLAGS` stay, and so does a `-trimpath` or `-trimpath=false` of the job. It breaks tests that find their files with `runtime.Caller(0)`: see [build-cache.md](build-cache.md#sharing-between-checkout-directories---trimpath). |

All servers are asked at the same time and have 1 second to answer; one that does not is left out. See
[build-cache.md](build-cache.md#package-proxies-on-the-lan) for the two proxies.

`silo hook docker-args` is for a job that calls `docker run` itself: it prints, as one line of quoted shell words, the
flags that give the container the same caches. Use it through `eval`, and never as a bare `$(...)`:

```sh
eval "set -- $(silo hook docker-args)"
docker run --rm "$@" golang:1.25 go test ./...
```

The token's value is never printed: the flags are `-e CI_JOB_TOKEN` and, for sccache and Turborepo,
`-e TURBO_TOKEN="${CI_JOB_TOKEN}"`, or `-e TURBO_TOKEN` when the job has exported that. See
[build-cache.md](build-cache.md#containers-a-job-starts-itself-silo-hook-docker-args) for what this means for `ps`. It takes the
flags of `silo hook env`, with these differences:

| flag | default | meaning |
| --- | --- | --- |
| `--silo-bin PATH` | this executable, on Linux | The binary of the host that is mounted into the container. |
| `--gradle-ro-cache DIR` | `$GRADLE_RO_DEP_CACHE`, else as above | Mounted read-only at `/gradle-ro`. |
| `--go-cache-dir DIR` | none | Directory of the host that is mounted as the container's Go cache directory. |
| `--container-silo PATH` | `/usr/local/bin/silo` | Where the binary is in the container. |
| `--container-go-cache DIR` | `/tmp/silo-gocache` | `SILO_GO_CACHE_DIR` in the container. |

With `--trimpath` the container gets the job's `GOFLAGS` with `-trimpath`, in place of a `GOFLAGS` of the image.

`silo hook buildx-args` is for a job that calls `docker build` or `docker buildx build`: it prints, as one line of quoted
shell words, the `--build-arg` flags that point the build at the package proxies that answer. Use it through `eval` too:

```sh
eval "set -- $(silo hook buildx-args)" && docker buildx build "$@" -t app .
```

The flags are `--build-arg GOPROXY=...` for the Go proxy, and `npm_config_registry`, `BUN_INSTALL_REGISTRY`,
`YARN_NPM_REGISTRY_SERVER` and, for an `http://` proxy, `YARN_UNSAFE_HTTP_WHITELIST` for the npm one. A stage of the
Dockerfile gets those it declares with `ARG`; there is an example in
[build-cache.md](build-cache.md#image-builds-silo-hook-buildx-args). It needs neither `SILO_URL` nor `CI_JOB_TOKEN`, and
prints nothing when no proxy is configured or none answers within 1 second. It takes only these flags:

| flag | default | meaning |
| --- | --- | --- |
| `--dir DIR` | `$CI_PROJECT_DIR`, else `.` | Where to look for a `.npmrc`, `.yarnrc`, `.yarnrc.yml` or `bunfig.toml` that names a registry; the npm proxy is then left out. |
| `--go-proxy URL` | `$SILO_GO_PROXY` | Go module proxy on the LAN. |
| `--npm-proxy URL` | `$SILO_NPM_PROXY` | npm registry proxy on the LAN. |

Build arguments stay in the image's history, so it never prints the token, and leaves out a proxy whose URL has a user or
a password.

`silo hook post-build` is for `post_build_script`: it drops the [`silo db`](db.md) leases of `$CI_JOB_ID`, and does
nothing on a host without the engine.

| flag | default | meaning |
| --- | --- | --- |
| `--socket PATH` | `$SILO_DB_SOCKET`, else `/run/silo/db.sock` | The `silo db` daemon's socket. |

### `silo wait-io`

Fail-open PSI pressure gate for CI jobs. Reads `/proc/pressure/io` and waits while the chosen `avg10` metric stays
at or above `--threshold`, up to `--timeout`. `--max-cpu-psi` and `--max-mem-psi` add the CPU and memory pressure to
the gate: the job then starts once every one of them is below its limit in the same reading. Always exits 0, also
once the timeout expires; a pressure the kernel does not report holds nothing up.

A virtual machine does not see how busy the machine below it is. `--peer HOST` adds that host's pressure, as the pool
server at `--server` last heard it (`GET /api/v1/pressure`): each limit then holds for the highest of this host and its
peers. `--max-cpu-psi` and `--max-mem-psi` have to be set for the peer's CPU and memory to count.

```sh
silo wait-io --peer ci-host-1 --max-cpu-psi 60 --max-mem-psi 20 --timeout 5m
```

What a peer reports is the `some` pressure over about a minute, also with `--metric full`, and it is up to a minute
old. A server that does not answer within 1 second, a peer it does not know and a reading older than 180 seconds hold
nothing up; a JSON line on stderr says so once, and another says which peer the job waits for.

| flag | default | meaning |
| --- | --- | --- |
| `--threshold PCT` | `20` | Wait while `avg10` is at or above this percentage. |
| `--metric full\|some` | `full` | Which `/proc/pressure/io` line to gate on (`full` or `some`). |
| `--max-cpu-psi PCT` | `0` (off) | Also wait while the `some avg10` of `/proc/pressure/cpu` is at or above this percentage. |
| `--max-mem-psi PCT` | `0` (off) | Also wait while the `some avg10` of `/proc/pressure/memory` is at or above this percentage. |
| `--peer HOST` | none | Also go by the pressure of this host, by its name on the pool server. Repeatable. |
| `--server URL` | `$SILO_URL` | Pool server to ask about the peers. Not asked without `--peer`. |
| `--timeout DUR` | `60s` | Maximum wait before proceeding anyway. |
| `--poll DUR` | `1s` | Polling interval while waiting. |
| `--quiet` | off | Suppress stderr wait and resume messages. |

## Other

`silo version` prints the build version. `silo help` prints the usage.
