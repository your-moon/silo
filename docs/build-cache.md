# Build cache and Gradle

The pool server has one build cache for Gradle, [Go](#go-gocacheprog), [Turborepo](#turborepo),
[Rust and C++ through sccache](#rust-and-c-sccache) and [Bazel or anything that speaks HTTP](#bazel-and-plain-http).
[`silo hook`](#every-job-of-a-runner-silo-hook) turns it on for every job of a runner.

Gradle forbids sharing a `GRADLE_USER_HOME` between machines (its cross-process locks talk to the lock owner over
localhost), so unlike a Go cache there is no shared directory. Silo gives Gradle the three things Gradle does
support. Each is generic: one config line or one CI line, nothing per project.

1. [A Gradle home is evicted by unit, not whole.](#gradle-home-eviction)
2. [A remote build cache on the pool server.](#remote-build-cache)
3. [A read-only dependency cache per host.](#read-only-dependency-cache)

## Gradle home eviction

A `clean: true` cache entry whose items are Gradle homes sets `evict: gradle` (with `evict_match: '^gradle-home-'`
when the glob also matches other caches). A home is recognised by `caches/` or `wrapper/dists/`; a directory that
is not one is evicted whole and the scan says so in its warnings. The units each have their own idle time (the
newest mtime or atime inside it; Gradle touches build cache entries on use, so this holds on a `noatime` mount):

| unit | refill cost (idle time is divided by) |
| --- | --- |
| `caches/build-cache-1/<entry>` | 1 |
| `wrapper/dists/<dist>`, all but the newest used | 2 |
| `caches/<gradle version>/`, all but the newest used | 2 |
| `daemon/<version>/` | 2 |
| `caches/transforms-*/<hash>`, `caches/jars-*/<hash>` | 4 |
| `caches/modules-2` (the downloads), whole | 8 |

The ranking sees `idle / divisor`, so at the same cutoff a build cache entry idle 8 days goes with a `modules-2`
idle 64 days: stale and cheap goes first, the downloads last. `native/`, `jdks/`, `journal-1` and anything else are
never touched. A home that a running container has bind-mounted is in use and is neither planned nor evicted.

## Remote build cache

The pool server stores build outputs, so a job on any runner takes them instead of running the task. The store is
generic (`internal/buildcache`: a namespace per project, temp file plus rename, an entry size cap, mtime touched on
a hit, counters per protocol). Each tool's protocol is a thin adapter over it:

| tool | routes | stored as |
| --- | --- | --- |
| Gradle | `GET\|HEAD\|PUT /gradle/cache/<key>` | `gradle` |
| Go | `GET\|HEAD\|PUT /go/cache/<key>`, `GET\|PUT /go/cache/action/<action id>` | `go` |
| Turborepo | `GET\|HEAD\|PUT /v8/artifacts/<hash>`, `GET /v8/artifacts/status` | `turbo` |
| sccache | `GET\|HEAD\|PUT\|MKCOL\|PROPFIND /sccache/<path>` | `sccache` |
| Bazel, plain HTTP | `GET\|HEAD\|PUT /cas/<key>` and `/ac/<key>` | `cas` |

Server side, in the `silo.yaml` that `silo serve --config` reads (and in the host's `fleet.yaml` entry, so the
host's own scan keeps the same item):

```yaml
build_cache: {dir: /var/lib/silo/pool/buildcache, max_entry: 100MiB, max_size: 50GiB}
```

`dir` must be writable by the service (the shipped unit allows `/var/lib/silo`). It is added as a `clean: true`,
`evict: files` job cache (weight 4), so the normal plan frees it, oldest used first, when the disk is short.
`fleet.yaml` needs `gitlab_url`, as for `silo memo`.

**Size cap.** With `max_size` the server also bounds the store itself, without waiting for a disk to be short or for
`silo apply` to run. When an upload takes the store over `max_size`, the server deletes the least recently used
entries, of any project and protocol, until it is down to 85% of it. That happens in the background, at most once
every 2 minutes, and no upload waits for it. Entries stored or read in the last 2 minutes are never deleted, so a
burst of uploads can leave the store over the cap until an upload a few minutes later. The cap is on bytes on disk,
after compression. Set it well above `max_entry`. Without it (the default) only the normal plan frees the store; with
it that still works as before.

Authentication is the job token, in whichever place the tool can put it: the Basic-auth password (the user name is
anything), `Authorization: Bearer` or a `JOB-TOKEN` header. The server verifies it like
the memo does: `GET <gitlab_url>/api/v4/job`, the job must be running, identity `p<project id>`, a verified token
cached for an hour. Entries are stored under `<dir>/p<id>/<protocol>/<key[:2]>/<key>`; a project never sees another's.
When GitLab reports a job's branch and the project's default branch, non-default branches and merge-request
pipelines write to `<dir>/p<id>_branch/...` while still falling back to `<dir>/p<id>/...` on reads, so an untrusted
branch benefits from warm default-branch caches without being able to poison them.
A read that cannot be answered for any reason (bad token, GitLab down, store error) is a 404, so the tool builds. A
write is never dropped silently: 401 for a refused token, 413 over the entry cap, 503 when GitLab cannot be asked,
500 for a store error; the tool logs it and keeps building. The pool page has a "Build cache" section with one row
per protocol: entries and size on disk, hits, misses, hit rate and stores since the server started.

`/metrics` has the same per protocol (`silo_buildcache_*{proto}`) and, per project, `silo_buildcache_project_hits_total`,
`silo_buildcache_project_misses_total` and `silo_buildcache_project_bytes`, with the labels `namespace` (`p<id>`, or
`p<id>_branch`) and `proto`. A lookup counts for the namespace of the job that asked, also when the default branch's
entry answered it, so the hit rate of `p<id>_branch` is what the branches saw. Lookups with a token GitLab refused are
only in the numbers per protocol.

`GET /api/v1/cache-stats` has the per-project numbers too, as `build_cache_projects`: one object per namespace and
protocol with entries, bytes, hits, misses, puts and rejected uploads. It names projects by namespace. The caches page's
JSON shows a project's path instead, as `group/app` and `group/app (branch)`, once a job of it is on record, and under
`ui_projects` only the team's own.

**Compression.** An entry of 1 KiB or more is stored gzip-compressed when that makes it smaller; one that is
compressed already (most Gradle, Turborepo and sccache entries) is stored as it is. It stays one file, which starts
with `SILOGZ1\0` and the uncompressed size, so eviction and the sizes on the page work with what is really on disk. A
client that accepts gzip gets the stored bytes, without compressing again; for any other the server decompresses.
`max_entry` is on the uncompressed size. Entries stored by an older server stay valid. An older server does not know
the format: after a downgrade, empty the cache directory.

Adoption, once per runner or image: `silo gradle init [GRADLE_USER_HOME]` writes `init.d/silo.gradle.kts`
(idempotent). In a job pass the variables the script reads:

```sh
docker run ... -v /tmp/gradle-home-X:/gradle -e GRADLE_USER_HOME=/gradle -e SILO_URL -e CI_JOB_TOKEN ... gradle build
```

With `SILO_URL` and `CI_JOB_TOKEN` both set the script enables the build cache and adds a remote HTTP build cache
at `$SILO_URL/gradle/cache/` (push on, insecure protocol allowed for the LAN). Without them it does nothing, so a
laptop build is unchanged.

This is the job Gradle's own build cache node, Develocity, bazel-remote and sccache do too. Silo's store is smaller
and tied to GitLab job tokens; see the [README](../README.md#related-projects) for when to use those instead.

### Go (`GOCACHEPROG`)

Go 1.24+ supports an external build cache helper via `GOCACHEPROG`. Silo implements it on the same content-addressed
store under `/go/cache/<key>` (authenticated with `JOB-TOKEN`, isolated per project `p<id>`, sharded across `00..ff`
hex buckets):

```sh
GOCACHEPROG="silo gocacheprog" go test ./...
```

Inside a Go container on a shell runner, mount the static binary and pass `SILO_URL` and `CI_JOB_TOKEN`;
[`silo hook docker-args`](#containers-a-job-starts-itself-silo-hook-docker-args) prints these flags:

```sh
docker run --rm -v /usr/local/bin/silo:/usr/local/bin/silo:ro \
  -e SILO_URL -e CI_JOB_TOKEN -e GOCACHEPROG="/usr/local/bin/silo gocacheprog" \
  golang:1.25 go test ./...
```

Local hits stay on disk (sub-millisecond); misses pull from the pool server over pooled HTTP connections, gzip on
the wire, so runners share one Go build and test cache without NFS/virtiofs. A lookup is one request: `GET
/go/cache/action/<action id>` answers with the output itself and, in `X-Silo-Output-ID`, `X-Silo-Output-Size` and
`X-Silo-Output-Time`, what the action says about it. A miss is a 404 with `X-Silo-Action-Miss: 1`; from a 404 without
it the helper learns that the server is older and asks for action and output one after the other.

An upload is one request too: `PUT /go/cache/action/<action id>` with the output as the body (`Content-Encoding: gzip`
is taken), `X-Silo-Output-ID`, `X-Silo-Output-Time` (RFC 3339) and, optionally, `X-Silo-Output-Size`, the uncompressed
size. The answer is 201. An output that the job can read already is not stored again: a branch that compiles what the
default branch has compiled adds only the action. The other way round is never done, as it would let a branch into the
default branch's cache. When the helper knows that the server has the output, it sends `X-Silo-Has-Output: 1` and no
body; 412 then means that the output is gone (evicted) and has to be sent. 409 means that another output is stored
under this id: send its size, and it is replaced. An older server answers 404 or 405, and the helper goes back to
storing output and action one after the other.

Uploads run in the background, 16 at a time, from a queue of 4096. What does not fit is not uploaded, so that the build
never waits; at the end of the build the helper waits up to 30 seconds for the queue. To see what the cache did for a
job, set `SILO_GO_CACHE_STATS=1` (or `--stats`). Each `go` command then logs one JSON line to stderr, with the numbers as
fields and in a `summary`:

```
silo gocacheprog: 420 local hits, 180 remote hits, 12 misses, 12 uploaded (1.4 MiB), 35.2 MiB downloaded
```

Sizes are uncompressed; an output the server had already counts as 0. `N dropped` at the end is what was not uploaded.

Non-default branches
and merge-request pipelines are automatically isolated to `p<id>_branch` on write
while reading through from `p<id>`; you can also set `--read-only` (or `SILO_GO_CACHE_READONLY=1`) to skip remote
uploads altogether. All remote failures fail open to local compilation.

### Turborepo

```sh
export TURBO_API="$SILO_URL" TURBO_TEAM=silo TURBO_TOKEN="$CI_JOB_TOKEN"
turbo run build
```

`TURBO_TEAM` can be anything but must be set; the job token decides the project. Signed artifacts
(`remoteCache.signature` in `turbo.json`) do not work: the server does not keep the signature (`x-artifact-tag`), so
Turborepo refuses what it gets back. Nx's own remote cache client uses another API (`/v1/cache/<hash>`), which the
server does not have; only an Nx task runner that speaks Turborepo's API can use this one.

### Rust and C++ (sccache)

```sh
export SCCACHE_WEBDAV_ENDPOINT="$SILO_URL/sccache" SCCACHE_WEBDAV_USERNAME=silo SCCACHE_WEBDAV_PASSWORD="$CI_JOB_TOKEN"
export RUSTC_WRAPPER=sccache
cargo build
```

This is as much WebDAV as sccache uses, not a file share. The path of an entry becomes its key, with `_` for `/`.
sccache does not start when it cannot reach its storage, and then the build fails: this is the one cache here that
does not fail open by itself. `silo hook env` asks the server first and leaves sccache alone when it does not answer.
sccache's server keeps the token it was started with, so on a shell executor run `sccache --stop-server` at the end of
a job.

### Bazel and plain HTTP

```sh
bazel build --remote_cache="http://silo:$CI_JOB_TOKEN@silo.example.com:4180" //...
curl -fsS -H "JOB-TOKEN: $CI_JOB_TOKEN" -T out.tar "$SILO_URL/cas/$(sha256sum out.tar | cut -d' ' -f1)"
```

`/cas/` is for blobs by content hash, `/ac/` for action results; the two do not share keys. A key has 1 to about 120
letters, digits, `.`, `_` and `-`. The server does not check a blob against its hash; Bazel does.

## Every job of a runner: `silo hook`

One change to the runner's `config.toml` turns the cache on for all of its jobs, with nothing to do in any project:

```toml
[[runners]]
  environment = ["SILO_URL=http://silo.example.com:4180"]
  pre_build_script = 'eval "$(/usr/local/bin/silo hook env)"'
  post_build_script = "/usr/local/bin/silo hook post-build || true"
  [runners.docker]
    volumes = ["/usr/local/bin/silo:/usr/local/bin/silo:ro", "/var/lib/silo/gradle-ro:/var/lib/silo/gradle-ro:ro", "/cache"]
```

The scripts run inside the job's container, so the binary has to be mounted there (the release binaries are static).
Keep the quotes around `$(...)`. An image without the binary only logs that it was not found.

`silo hook env` looks at the root of the work tree:

| file | what it does |
| --- | --- |
| `go.mod` | exports `GOCACHEPROG` |
| `build.gradle`, `settings.gradle` (also `.kts`) | writes the init script into `$GRADLE_USER_HOME` when that is set; exports `GRADLE_RO_DEP_CACHE` when the [read-only cache](#read-only-dependency-cache) is there |
| `Cargo.toml` | exports `SCCACHE_WEBDAV_*`, and `RUSTC_WRAPPER=sccache` when the image has `sccache`; nothing when the server does not answer within 1 second |
| `turbo.json` | exports `TURBO_API`, `TURBO_TEAM` and `TURBO_TOKEN` |
| `go.mod`, with `--trimpath` | exports `GOFLAGS` with `-trimpath`, see [below](#sharing-between-checkout-directories---trimpath) |
| `go.mod`, with `--go-proxy` | exports `GOPROXY`, see [package proxies](#package-proxies-on-the-lan) |
| `package.json` or a lock file, with `--npm-proxy` | exports `npm_config_registry`, `YARN_NPM_REGISTRY_SERVER` and `BUN_INSTALL_REGISTRY`, see [package proxies](#package-proxies-on-the-lan) |

A tool the job has configured itself is left alone (`GOCACHEPROG`, `GRADLE_RO_DEP_CACHE`, `SCCACHE_WEBDAV_ENDPOINT`,
`RUSTC_WRAPPER` or any `TURBO_*` of these is set). The token is printed as `"${CI_JOB_TOKEN}"`, not as its value.
Containers a job starts itself (`docker run`) get none of this: see [below](#containers-a-job-starts-itself-silo-hook-docker-args).
Nor do [image builds](#image-builds-silo-hook-buildx-args).

`silo hook post-build` drops the job's `silo db` leases. GitLab Runner does not run `post_build_script` after a failed
script; those leases go when their `--ttl` ends. The flags of both are in the [command reference](cli.md#silo-hook).

### Sharing between checkout directories: `--trimpath`

Go puts the directory of a package into the key of its cache entry. GitLab Runner checks a project out under
`builds/<runner token>/<slot>/...`, so by default a job gets no hits for the project's own packages from another host or
even from another slot of the same runner. With `-trimpath` the directory is not part of the key. Turn it on for a
runner or, better, for one project after another, with a variable or with `silo hook env --trimpath`:

```yaml
variables:
  SILO_GO_TRIMPATH: "1"
```

`silo hook env` then adds `-trimpath` to `GOFLAGS` in every work tree with a `go.mod`, and `silo hook docker-args` passes
the result on to the container, where it takes the place of a `GOFLAGS` of the image. The other flags in the job's
`GOFLAGS` stay.

**It is off by default because it can break tests.** With `-trimpath`, `runtime.Caller(0)` gives
`example.com/app/db/db_test.go` and not a path on the disk. A test that finds its fixtures or migrations relative to
that then fails with "no such file or directory". Look for it first:

```sh
grep -rn 'runtime\.Caller' --include='*_test.go' .
```

`go test` runs each test in the directory of its package, so `os.ReadFile("testdata/x.sql")` works either way. A project
that can not change its tests opts out of a runner's setting with `GOFLAGS: "-trimpath=false"`, which the hook leaves as
it is. Stack traces show the shortened paths too.

### Package proxies on the LAN

Silo has no package proxy of its own, but `silo hook` can point every job at the ones you run: an Athens (or another Go
module proxy) and a Verdaccio (or another npm registry proxy). Name them once in the runner's `config.toml`, or with
`--go-proxy` and `--npm-proxy`:

```toml
  environment = ["SILO_URL=http://silo.example.com:4180", "SILO_GO_PROXY=http://192.0.2.10:3000", "SILO_NPM_PROXY=http://192.0.2.10:4873"]
```

Both `silo hook env` and `silo hook docker-args` first ask whether the proxy is up: `/healthz` of the Go one (`/` when it
has no such route) and `/-/ping` of the npm one. All servers are asked at the same time, so a job waits at most 1 second
in all, and one that does not answer is left out with a line on stderr. Like the rest of the hook this needs `SILO_URL`.
An image build does not see the job's environment: for `docker build` there is
[`silo hook buildx-args`](#image-builds-silo-hook-buildx-args), which needs only the proxies.

- **Go.** `GOPROXY` becomes `<url>|https://proxy.golang.org,direct`. The `|` lets Go go on after any error, so a proxy
  that restarts in the middle of a job does not fail it; after a `,` Go goes on only when a module is not found. That
  also means the proxy can not be used to block modules.
- **npm, pnpm, Yarn and Bun.** `npm_config_registry`, `YARN_NPM_REGISTRY_SERVER` and `BUN_INSTALL_REGISTRY` become
  `<url>`. For an `http://` proxy `YARN_UNSAFE_HTTP_WHITELIST` gets its host too, without which Yarn 2 and later refuse
  it. These tools have no second registry to go on to: a proxy that stops after the check fails the install.
- **What the job has set stays.** Each variable is set only when the job has not set it. The npm ones are left out
  altogether when `.npmrc`, `.yarnrc`, `.yarnrc.yml` or `bunfig.toml` in the root of the work tree names a registry, as
  the variables would win over it. A registry for one scope (`@acme:registry=...`) is no obstacle.

### Containers a job starts itself: `silo hook docker-args`

A job of a shell runner that calls `docker run` passes neither its environment nor the `silo` binary on to the
container. `silo hook docker-args` prints the flags that do, for the tools it finds in the work tree:

```sh
eval "set -- $(silo hook docker-args)"
docker run --rm -v "$PWD:/src" -w /src "$@" golang:1.25 go test ./...
```

The output is shell words, quoted where needed, so it has to go through `eval`; a bare `docker run $(silo hook
docker-args)` breaks at the space in `GOCACHEPROG`. The form above evals nothing but the flags. The short form

```sh
eval "docker run --rm $(silo hook docker-args) golang:1.25 go test ./..."
```

works too, but the shell then expands the rest of the line twice: put a `\` before a `$` that is meant for the container.

| when | flags |
| --- | --- |
| always | `-v <silo>:/usr/local/bin/silo:ro -e SILO_URL=<url> -e CI_JOB_TOKEN` |
| `go.mod` | `-e 'GOCACHEPROG=/usr/local/bin/silo gocacheprog' -e SILO_GO_CACHE_DIR=/tmp/silo-gocache` |
| `build.gradle`, `settings.gradle` (also `.kts`) | `-v <cache>:/gradle-ro:ro -e GRADLE_RO_DEP_CACHE=/gradle-ro` when the host has the read-only cache |
| `Cargo.toml` | `-e SCCACHE_WEBDAV_ENDPOINT=... -e SCCACHE_WEBDAV_USERNAME=silo -e SCCACHE_WEBDAV_PASSWORD=...` when the server answers |
| `turbo.json` | `-e TURBO_API=... -e TURBO_TEAM=silo -e TURBO_TOKEN=...` |
| `go.mod`, with `--trimpath` | `-e GOFLAGS=...`, the job's own with `-trimpath` |
| `go.mod`, with `--go-proxy` | `-e 'GOPROXY=...'` when the proxy answers |
| `package.json` or a lock file, with `--npm-proxy` | `-e npm_config_registry=... -e YARN_NPM_REGISTRY_SERVER=... -e BUN_INSTALL_REGISTRY=...` when the proxy answers |

**The token.** Its value is never printed. `-e CI_JOB_TOKEN` has no value: docker takes it from its own environment. sccache
and Turborepo want it under another name. When the job's environment has it there, as after `silo hook env`, that is
`-e TURBO_TOKEN` as well. Otherwise it is `-e TURBO_TOKEN="${CI_JOB_TOKEN}"`, which the job's shell fills in, so
the token is in the command line of `docker run` for as long as that runs, where other users of the host can see it with
`ps`. To avoid that, run `eval "$(silo hook env)"` first. Do not use `set -x` around either.

What to know about the container:

- It has to reach the server: a `SILO_URL` with `localhost` needs `--network host`.
- `RUSTC_WRAPPER=sccache` is not set, as only you know whether the image has `sccache`. A Gradle image needs the init
  script in its `GRADLE_USER_HOME`; when the job has that variable, the script is written there, so mount that directory.
- The Go cache in the container goes away with it. With `--go-cache-dir DIR` that directory of the host is mounted
  instead; the container's user must be able to write to it.
- `SILO_GO_CACHE_READONLY` and `SILO_GO_CACHE_STATS` are passed on when the job has them.

Like the other hooks it exits 0 whatever happens. Without a server URL or a token it prints nothing, and `docker run`
goes on without a cache. What would stop the container or the build is left out, with a line on stderr: a binary
that is not there or not for Linux, a path with a colon, a server that does not answer sccache.

### Image builds: `silo hook buildx-args`

The `RUN` steps of `docker build` and `docker buildx build` do not see the job's environment, so what `silo hook env` has
set does nothing there. `silo hook buildx-args` prints the [package proxies](#package-proxies-on-the-lan) as
`--build-arg` flags. In `.gitlab-ci.yml`, with `SILO_GO_PROXY` and `SILO_NPM_PROXY` set on the runner:

```yaml
image:
  stage: build
  script:
    - eval "set -- $(silo hook buildx-args)" && docker buildx build "$@" -t "$CI_REGISTRY_IMAGE:$CI_COMMIT_SHA" .
```

In the `Dockerfile`, each stage names the ones it uses, after its `FROM` and before the first download:

```dockerfile
FROM node:22 AS web
ARG npm_config_registry
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.25 AS backend
ARG GOPROXY
WORKDIR /src
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
RUN CGO_ENABLED=0 go build -o /app .

FROM gcr.io/distroless/static
COPY --from=web /web/dist /web
COPY --from=backend /app /app
ENTRYPOINT ["/app"]
```

Write `ARG GOPROXY` without a `=`: without a `--build-arg`, as on a laptop or when the proxy is down, the variable is then
not set and the tool uses its own default.

| when | flags |
| --- | --- |
| `--go-proxy` answers | `--build-arg 'GOPROXY=<url>\|https://proxy.golang.org,direct'` |
| `--npm-proxy` answers | `--build-arg npm_config_registry=<url>` (npm, pnpm, Yarn 1), `--build-arg BUN_INSTALL_REGISTRY=<url>`, `--build-arg YARN_NPM_REGISTRY_SERVER=<url>` (Yarn 2 and later) |
| that one is `http://` | also `--build-arg YARN_UNSAFE_HTTP_WHITELIST=<host>`, which Yarn 2 and later need |

- It does not look for a `go.mod` or `package.json`, as in a monorepo those are further down. Docker ignores a build
  argument that no stage declares; at most it prints a warning.
- The npm ones are left out when `.npmrc`, `.yarnrc`, `.yarnrc.yml` or `bunfig.toml` in the root of the work tree names a
  registry. For one further down, such as `web/.npmrc`, leave the `ARG` out of the stage that uses it.
- `GOPROXY` and the like in the job's environment change nothing, as `silo hook env` may have set them. To use another
  value, put your own `--build-arg` after `"$@"`: the last one counts.
- The build has to reach the proxy from its own network, so a proxy on `localhost` does not work.
- The value of an `ARG` is part of the layer cache's key. When a proxy goes down or comes back, the `RUN` steps after the
  `ARG` run again.
- **No secrets.** Build arguments stay readable in the image's history. The job token is never printed, and a proxy whose
  URL has a user or a password is left out, with a line on stderr.

It needs neither `SILO_URL` nor `CI_JOB_TOKEN`, and always exits 0. When no proxy is configured or none answers within 1
second it prints nothing, and the build goes on without them.

## Read-only dependency cache

`silo gradle seed-ro --from 'GLOB' --to DIR` builds `DIR/<timestamp>/modules-2` as the union of the matching homes'
`caches/modules-2/files-2.1` (dependency files are named by their hash, so the union is exact; hard linked when the
filesystem allows) and, per `metadata-*` name, the newest home's copy. `*.lock` and `gc.properties` are left out. It
then flips `DIR/current` (a symlink) with one rename. It keeps the new and the previous generation and deletes
older ones unless a running container has one mounted (when Docker cannot be asked, none is deleted). It builds
only when a source home changed.

On a host set `gradle_ro_cache: {from: [...], to: DIR}` and the 5-minute `silo apply --yes` timer runs it, at most
daily and only when a home changed. `to` is added to the apply unit's writable roots (`silo apply --print-roots`;
run `install.sh` again after changing it). In a job:

```sh
-v DIR/current:/gradle-ro:ro -e GRADLE_RO_DEP_CACHE=/gradle-ro
```

A fresh, empty `GRADLE_USER_HOME` then resolves what the cache holds without downloading it.
