# Silo

[![CI](https://github.com/your-moon/silo/actions/workflows/ci.yml/badge.svg)](https://github.com/your-moon/silo/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/your-moon/silo.svg)](https://pkg.go.dev/github.com/your-moon/silo)
[![Go Report Card](https://goreportcard.com/badge/github.com/your-moon/silo)](https://goreportcard.com/report/github.com/your-moon/silo)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

Silo keeps the disks of self-hosted CI runners full of the cache that is worth keeping, and gives CI jobs a few
shortcuts that need the same data.

## Why it exists

A self-hosted CI runner is fast because its caches are warm: Go build caches, Gradle homes, Docker layers, runner
checkouts. They also fill the disk. The usual answers are a nightly `docker system prune`, which throws away warm
cache with the cold, or a full disk at 3 a.m., which fails builds. Silo asks for each disk what it can clear before
the disk fills and what that costs the next build, and clears the cheapest-to-refill bytes first, only when free
space drops below a headroom, and never more than needed.

## What is in it

- **Cache eviction by value.** Items are ranked by idle time divided by the cost to refill, not by size. Each disk
  has its own headroom of free space (the larger of a configured minimum and 1.5 times the biggest recent burst).
  Caches can be freed in parts: idle files, idle git checkouts, or the units of a Gradle home.
- **A pool page across hosts.** One small server collects a scan from every host and shows one line per host,
  riskiest first, with growth, days until full, budgets per project, job times per runner pool and where each
  project's caches are warm or cold.
- **`silo memo`: step skipping.** Put it in front of any CI command; the command is skipped when the project
  already passed it on exactly the same inputs (tracked files, env variables, image digests).
- **`silo db`: warm throwaway databases.** A Postgres per host on tmpfs, with a migrated template per hash of your
  migrations; a job leases a copy in milliseconds.
- **A build cache store and Gradle adapter.** The pool server stores Gradle task outputs per project, checked
  against GitLab job tokens.
- **Gradle home handling.** Eviction by unit, and a read-only dependency cache built from a host's Gradle homes.
- **Forecasts and alerts.** Days until full from the growth of each disk, budgets per owner, alert routes to
  webhooks.

Only `silo apply --yes` deletes. In mode `auto` it empties the directories you list as `clean: true` in the host's own
config and, with `docker: true` (the default), evicts Docker data through the Docker API: runner cache volumes and
images Silo can attribute to an owner. A host in `observe` mode logs what it would do and deletes nothing.

## Quickstart

Needs Go 1.25 or newer. The full walkthrough, with output, is in [docs/getting-started.md](docs/getting-started.md).

```sh
git clone https://github.com/your-moon/silo.git && cd silo
go build -o silo ./cmd/silo

# one host: make a demo cache, describe it, scan, see what would be picked (Linux or macOS)
mkdir -p demo/go-build
for i in 1 2 3; do dd if=/dev/zero of=demo/go-build/f$i bs=1048576 count=20 2>/dev/null; done
touch -t 202001010000 demo/go-build/f1 demo/go-build/f2     # two old files, one new
cat > silo.yaml <<EOF
docker: false
caches:
  - {name: go-build, path: $PWD/demo/go-build, owner: ci-shared, kind: job-cache, clean: true, evict: files}
EOF
./silo scan --config silo.yaml --state-dir ./state
./silo plan --config silo.yaml --state-dir ./state --target-used 1    # an impossible 1% cap, so it picks the old files; executes nothing
./silo apply --config silo.yaml --state-dir ./state --target-used 1   # dry run: re-checks the pick, deletes nothing

# the pool server and one host joining it
head -c 24 /dev/urandom | base64 | tr -d '=/+\n' > enroll-token
./silo serve --listen 127.0.0.1:4180 --data ./pool --enroll-token-file enroll-token &
SILO_ENROLL_TOKEN=$(cat enroll-token) ./silo join --server http://127.0.0.1:4180 --token-file ./token
./silo scan --server http://127.0.0.1:4180 --token-file ./token --config silo.yaml --state-dir ./state
# open http://127.0.0.1:4180/
```

`silo apply --yes` is the step that deletes; it is Linux only. On servers, `deploy/install.sh` installs the units
and timers, and every other host joins with one line: see [docs/deployment.md](docs/deployment.md).

## Install

```sh
go install github.com/your-moon/silo/cmd/silo@latest
```

or build a static Linux binary:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o silo-linux-amd64 ./cmd/silo
```

One static binary, no daemon on an agent host: systemd timers run a scan every 15 minutes, a cleanup check every
5 minutes and a pulse (running jobs and load) every minute. The pool server is the same binary (`silo serve`).

## How it works

```mermaid
flowchart LR
  A["silo scan<br/>(every 15 min)"] --> B[("snapshot")]
  B --> C["plan: rank by idle time / cost to refill,<br/>per-disk headroom"]
  C --> D["silo apply --yes<br/>(every 5 min, sandboxed)"]
  D --> E[("regenerable cache only")]
  A -- push --> F["pool server<br/>web app, alerts, config"]
  F -- host config --> A
  G["CI job"] -- "silo memo / db / build cache" --> F
```

A scan measures mounts, directory caches and Docker. A plan picks the least valuable bytes of a disk that is below
its headroom. Apply re-checks the pick against the disk right now, deletes inside a systemd sandbox that can write
only the directories you marked clean, and records what it did. Hosts fetch their config from the pool server's
`fleet.yaml`, but the host's own file is the allow-list: the server can narrow what may be deleted, never widen it.
See [docs/concepts.md](docs/concepts.md) and [docs/architecture.md](docs/architecture.md).

## Why is my pipeline slow?

The pool server's first page answers that for a developer: how long each pipeline waited for a runner, how long it
ran, which jobs held the slots it waited for, and whether the server was short of CPU, memory or disk. With a
read-only GitLab token it also lists [which jobs wait now](docs/concepts.md#which-jobs-wait) and what for.

![The pipelines page: one change opened, with the reason it took long and its jobs on a time axis](docs/images/pipelines.png)

![A server: the jobs in its slots, CPU, memory, pressure and the programs behind them](docs/images/server.png)

![The queue page: a square per hour, stronger the longer jobs waited](docs/images/queue.png)

The Queue page shows at what hours jobs wait for each runner, and whose jobs they are. The numbers come from the runners' own journals; no
GitLab token is needed. See [the pages](docs/concepts.md#the-pages).

## Documentation

- [Getting started](docs/getting-started.md)
- [Concepts](docs/concepts.md): headroom, value order, eviction, budgets, config trust
- [Configuration](docs/configuration.md): every `silo.yaml` and `fleet.yaml` key
- [Command reference](docs/cli.md)
- [`silo memo`](docs/memo.md), [`silo db`](docs/db.md), [build cache and Gradle](docs/build-cache.md)
- [Deployment](docs/deployment.md), [Security](docs/security.md), [Architecture](docs/architecture.md), [FAQ](docs/faq.md)
- Sample report of one host (`silo report`): [host.html](docs/samples/host.html), rendered from synthetic data
- [Contributing](CONTRIBUTING.md), [Changelog](CHANGELOG.md), [Security policy](SECURITY.md)

## Status

Young. Version 0.1.0 runs in production on a small fleet of self-hosted GitLab runners. It is built
around GitLab CI with the `gitlab-runner` journal, Docker, systemd and Linux; other CI systems are untested. Expect
rough edges, read the "would evict" lines of observe mode for a few days before you let a host delete, and open an
issue when something is wrong.

## Related projects

Silo borrows ideas from, and overlaps with, tools that do one part of this well. For one host or one kind of cache
you may be better served by them.

**Disk cleanup**

- GitLab Runner's `clear-docker-cache` script prunes runner cache volumes. Use it if volumes are your only problem
  and a scheduled prune is acceptable; Silo adds ranking, per-disk headroom and directory caches.
- [docuum](https://github.com/stepchowfun/docuum) evicts least recently used Docker images when disk space runs
  low. Silo applies the same least-recently-used idea beyond images (directories, volumes, build cache) and weighs
  the cost to refill. If you only have Docker images to manage, docuum is simpler.
- BuildKit's own garbage collection policy (`keepStorage` and GC rules in `buildkitd.toml`, or `docker buildx
  prune --keep-storage`) already bounds BuildKit's cache. Use that when BuildKit is the only thing that fills the
  disk.

**Skipping work that already passed**

- [skip-duplicate-actions](https://github.com/fkirc/skip-duplicate-actions) for GitHub Actions, and the
  skip-if-this-tree-already-passed checks in the Git project's own CI, are the same idea for their platforms and
  are the better choice there. `silo memo` is a generic command wrapper for GitLab CI with an explicit key.
- Task caching in Bazel, Nx and Turborepo knows what each task reads and writes, so it is more precise than
  `silo memo`, whose key only covers the inputs you name. If your repository is already on one of them, use it.

**Warm databases for tests**

- [IntegreSQL](https://github.com/allaboutapps/integresql) and [pgtestdb](https://github.com/peterldowns/pgtestdb)
  use the same idea as `silo db`: a template database per hash of the migrations, copied for each test. `silo db`
  differs by living on the CI host as a tmpfs engine with leases, warm spares and eviction in Silo's own ranking. If
  your tests are Go and in one repository, those libraries are the more direct fit.

**Build caches**

- [bazel-remote](https://github.com/buchgr/bazel-remote), Gradle's build cache node and Develocity, and
  [sccache](https://github.com/mozilla/sccache) are full remote cache services. Silo's store is a small
  content-addressed store with a Gradle HTTP adapter, authenticated with GitLab job tokens. Use the dedicated
  services for large teams, other build tools or analytics.

**Hosted alternatives**

- Hosted fast-CI products such as [Depot](https://depot.dev), [Namespace](https://namespace.so) and
  [WarpBuild](https://www.warpbuild.com) keep warm caches and fast machines for you, as a paid cloud service. Silo
  is for teams that already run their own runners and want to keep them.

## License

Apache License 2.0. See [LICENSE](LICENSE).
