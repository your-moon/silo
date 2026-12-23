# Build cache and Gradle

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
a hit, counters per protocol). Gradle's HTTP build cache protocol is a thin adapter over it
(`GET|HEAD|PUT /gradle/cache/<key>`); other protocols can be added the same way.

Server side, in the `silo.yaml` that `silo serve --config` reads (and in the host's `fleet.yaml` entry, so the
host's own scan keeps the same item):

```yaml
build_cache: {dir: /var/lib/silo/pool/buildcache, max_entry: 100MiB}
```

`dir` must be writable by the service (the shipped unit allows `/var/lib/silo`). It is added as a `clean: true`,
`evict: files` job cache (weight 4), so the normal plan frees it, oldest used first, when the disk is short.
`fleet.yaml` needs `gitlab_url`, as for `silo memo`.

Authentication is the job token as the Basic-auth password (the user name is anything). The server verifies it like
the memo does: `GET <gitlab_url>/api/v4/job`, the job must be running, identity `p<project id>`, a verified token
cached for an hour. Entries are stored under `<dir>/p<id>/gradle/<key[:2]>/<key>`; a project never sees another's.
When GitLab reports a job's branch and the project's default branch, non-default branches and merge-request
pipelines write to `<dir>/p<id>_branch/...` while still falling back to `<dir>/p<id>/...` on reads, so an untrusted
branch benefits from warm default-branch caches without being able to poison them.
A read that cannot be answered for any reason (bad token, GitLab down, store error) is a 404, so Gradle builds. A
write is never dropped silently: 401 for a refused token, 413 over the entry cap, 503 when GitLab cannot be asked,
500 for a store error; Gradle logs it and keeps building. The pool page has a "Build cache" section with one row
per protocol: entries and size on disk, hits, misses, hit rate and stores since the server started.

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

Inside a Go container on a shell runner, mount the static binary and pass `SILO_URL` and `CI_JOB_TOKEN`:

```sh
docker run --rm -v /usr/local/bin/silo:/usr/local/bin/silo:ro \
  -e SILO_URL -e CI_JOB_TOKEN -e GOCACHEPROG="/usr/local/bin/silo gocacheprog" \
  golang:1.25 go test ./...
```

Local hits stay on disk (sub-millisecond); misses pull from the pool server over pooled HTTP connections with
transparent gzip wire compression for blobs of 1 KiB or larger so runners share one Go build and test cache without
NFS/virtiofs. Non-default branches and merge-request pipelines are automatically isolated to `p<id>_branch` on write
while reading through from `p<id>`; you can also set `--read-only` (or `SILO_GO_CACHE_READONLY=1`) to skip remote
uploads altogether. All remote failures fail open to local compilation.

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
