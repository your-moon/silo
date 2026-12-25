# Configuration

Silo reads one YAML file per host, `silo.yaml`. On a host that joined a pool, the same keys come from the pool
server's `fleet.yaml` and the local `/etc/silo/silo.yaml` is only the fallback and the allow-list of what may be
deleted (see [Config trust](concepts.md#config-trust)). Every key is optional. Without a file, `silo` uses the
defaults below. In mode `auto` the defaults still let `silo apply` evict Docker data (`docker: true`: runner cache
volumes, images that are unused and not under a `keep` rule); directories are only emptied when a `caches` entry is
marked `clean: true`. Start every host in `mode: observe`, which deletes nothing.

Sizes are written as `12GiB`, `100MiB`, `558.7MB` (binary `KiB MiB GiB TiB`, decimal `kB MB GB TB`). Durations
are Go durations (`15m`, `6h`). Globs in `path` use `*` and `?` and give one item per match.

Examples to start from: [`examples/ci-1.yaml`](../examples/ci-1.yaml) (runner host and pool server),
[`examples/ci-2.yaml`](../examples/ci-2.yaml) (a KVM guest) and [`examples/fleet.yaml`](../examples/fleet.yaml)
(both of them as one fleet file; a test checks it reproduces the two).

## silo.yaml

### Host and scan

| key | default | meaning |
| --- | --- | --- |
| `mode` | `auto` | `auto`: cleanup as configured. `observe`: `silo apply` plans every cycle and logs `would evict`, deletes nothing. `paused`: `silo apply` exits at once. |
| `scan_interval` | `15m` | The period of the scan timer. A scan older than three intervals is stale and raises an alert. |
| `docker` | `true` | `false` turns Docker collection off. |
| `docker_command` | `docker` | Command used when the Engine API socket is not readable (for example `sudo -n docker`). Setting it forces the CLI path, whose sizes are rounded to three digits. |
| `buildx_builders` | none | CLI path only: extra BuildKit builders to list. |
| `builder_mounts` | none | Map of builder name to the mount point that holds its state, so its cache counts against the right disk. |
| `tmpfs_mounts` | none | tmpfs mounts to include as disks (they are skipped by default). |
| `walk_workers` | `4` | Threads of the directory walk. Walks run one at a time. |
| `max_io_pressure` | `20` | A due walk is skipped while `/proc/pressure/io` "full avg10" is at or above this percentage. |
| `walk_budget` | `3m` | Wall time per scan after which later due walks reuse their last size. |

### Naming things

| key | default | meaning |
| --- | --- | --- |
| `owners` | none | List of owner rules, first match wins. A rule matches a regex against a directory path, a volume name or an image reference. |
| `owners[].match` | none | Regular expression (required). |
| `owners[].owner` | none | Owner name given to what matches. |
| `owners[].kind` | any | Optional: `image`, `volume`, `buildcache` or `dir`; the rule then applies to that kind only. |
| `projects` | none | Map of GitLab project id to a name. A runner cache volume carries the id in its `project.id` label or its name; without an entry the owner is `project-<id>`. |
| `registry_hosts` | none | Container registry hosts whose image repositories name a project: `registry.example.com/acme/api:tag` is owned by `acme/api`. Empty: no image is mapped to a project path. |
| `keep` | none | Never proposed for deletion. Each entry sets one of the three keys below, as a glob. |
| `keep[].image` | none | Image reference glob (`node:*`). Any tag of an image counts; `docker.io/library/` is optional. |
| `keep[].volume` | none | Volume name glob. |
| `keep[].path` | none | Directory path glob. |

Owner order: the `owners` rules, then the runner label `project.id` or `project-<id>` in a volume name (looked up
in `projects`), then for images the project path under `registry_hosts`. What matches nothing is `unknown` and is
never proposed.

### Caches

`caches` lists directories to measure, and optionally to clean. A glob in `path` gives one item per match.

| key | default | meaning |
| --- | --- | --- |
| `caches` | none | List of directory caches. |
| `caches[].name` | none | Name shown on the pages. |
| `caches[].path` | none | Absolute path or glob. |
| `caches[].owner` | by owner rules | Owner of the items. |
| `caches[].kind` | `job-cache` | `proxy`, `build-cache` or `job-cache`. A `build-cache` entry (shared BuildKit state) is never cleaned, even with `clean: true`. |
| `caches[].every` | every scan | Walk at most this often (`6h`). Between walks the last size is reused and the report says so. |
| `caches[].clean` | `false` | `silo apply` may empty this directory's children, never the directory itself. Without it the entry is measured only. |
| `caches[].evict` | `whole` | How apply frees a `clean: true` entry: `whole` (empty it), `children` (idle direct children first), `files` (idle files first), `checkouts` (idle git checkouts first) or `gradle` (Gradle homes, by unit). Anything but `whole` needs `clean: true`. See [Concepts](concepts.md#evicting-parts-of-a-cache). |
| `caches[].evict_match` | all matches | Regex on a glob match's base name: only those matches use `evict`; the others stay `whole`. |
| `caches[].exclude` | none | Regex on a glob match's base name: matches are dropped from this entry so a sub-part can have its own entry. apply refuses an excluded path even if another `clean: true` glob matches it. |
| `caches[].identity` | the entry's name | Fleet-wide name of this cache, so the pool page can see "the same cache" on hosts that name it differently. A glob entry's matches are named `<identity>/<base name>`. |

### Free space and ranking

| key | default | meaning |
| --- | --- | --- |
| `disks` | none | Per mount, the free space cleanup keeps. |
| `disks[].mount` | none | Mount point (required). |
| `disks[].min_free` | larger of 10GiB and 5% of the disk | Free space to keep on that mount. |
| `weights` | `checkout: 0.5, image: 1, proxy: 2, cache: 4, buildkit: 4` | Cost to refill by class; an idle byte of a costlier class is evicted later. Values must be above 0. See [Value order](concepts.md#value-order). |
| `budgets` | none | What an owner is expected to hold. |
| `budgets[].owner` | none | Owner name, or `*` for every owner without its own line. |
| `budgets[].max` | none | Size. |
| `budgets[].enforce` | `false` | Informational unless `true`. Only an enforced budget ranks the owner's items first, raises an alert and gets a budget plan (`--budgets`). |
| `alerts` | built-in thresholds | Alert thresholds of this host. Routing is in `fleet.yaml`, see below. |
| `alerts.warn_pct` | `85` | Used percentage of a disk that raises a warning. |
| `alerts.crit_pct` | `95` | Used percentage that raises a critical alert. |
| `alerts.days_full` | `7` | Warn when the disk is forecast to fill in fewer days (needs at least 3 scans in 7 days and a growing disk). |
| `alerts.webhook_url` | ignored | Kept so old files parse. Webhooks are sent by the pool server from `fleet.yaml`. |

### What apply may remove besides caches

| key | default | meaning |
| --- | --- | --- |
| `apply` | none | Extra permissions for `silo apply`. |
| `apply.volumes` | none | Regexes of named Docker volumes apply may remove. Runner cache volumes (`runner-*-project-*-cache-*`) and anonymous volumes (64 hex characters) are always allowed; any other named volume may hold data and is skipped unless it matches. |
| `prewarm` | none | Base images apply keeps pulled while the host is idle. |
| `prewarm.images` | none | Full references the Docker API can pull, for example `docker.io/library/golang:1.24`. A pre-warmed image is kept even when no `keep` rule names it. |
| `prewarm.when` | `idle` | The only value. At most one image is pulled per apply cycle, and only when every disk is above its headroom plus hysteresis (a mount that holds only shared `services` does not count) and I/O pressure is below `max_io_pressure`. |

### Hosts that share hardware

| key | default | meaning |
| --- | --- | --- |
| `guests` | none | libvirt guest disks on this host, the fallback when the scan user cannot read `/etc/libvirt/qemu`. |
| `guests[].disk` | none | Clean absolute path of the guest disk file. |
| `guests[].host` | none | The host name the guest reports. |
| `vm_uuid` | from DMI | This guest's libvirt domain UUID, when `/sys/class/dmi/id/product_uuid` is not readable. |
| `guest_headroom` | `false` | `false`: the room guests may still grow into only raises an alert. `true` also reserves it (evicts ahead of the guests). |
| `services` | none | Shared cache services (registry mirror, Go or npm proxy, BuildKit), fleet level. They are measured, never cleaned, and count against no owner budget. A mount that holds nothing else is left to the service's own cleanup: apply does not report it as below its reserve. |
| `services[].name` | none | Unique name. |
| `services[].host` | none | The host that measures it. |
| `services[].path` | none | A directory the host measures. Set exactly one of `path` and `container`. |
| `services[].container` | none | A container or volume name whose size the host's Docker data already shows. |
| `services[].kind` | none | `mirror`, `proxy` or `buildkit`. |
| `services[].serves` | none | Host names or group names that use it. |

### Warm databases

`silo db serve` reads this block. Every key is optional; with no block the defaults apply. See [db.md](db.md).

| key | default | meaning |
| --- | --- | --- |
| `databases` | none | Warm database engines of this host. |
| `databases.postgres` | defaults below | The Postgres engine. |
| `databases.postgres.image` | `postgres:18` | Image of the engine. Must be 15 or newer (templates are copied with `STRATEGY FILE_COPY`). |
| `databases.postgres.tmpfs_size` | `4GiB` | RAM cap of the data directory; at least 256MiB. |
| `databases.postgres.max_templates` | `64` | The idlest template goes first when more exist. `-1` is no limit: only RAM evicts (above 90% of `tmpfs_size`). |
| `databases.postgres.max_leases` | `32` | Live leases per host; more get "lease limit reached". |
| `databases.postgres.port` | `54329` | Port on 127.0.0.1 and the Docker bridge. |
| `databases.postgres.spares` | `2` | Ready copies kept per template leased in the last 24 hours, 0 to 8: as many jobs at once get a database by a rename (about 1 ms). Each takes the RAM of its template and counts against `max_leases`. `0` keeps none. |

### Build cache and Gradle

| key | default | meaning |
| --- | --- | --- |
| `build_cache` | off | On the pool server: the remote build cache store. See [build-cache.md](build-cache.md). Its directory is added as a `clean: true`, `evict: files` job cache unless `caches` already lists that path. |
| `build_cache.dir` | none | Clean absolute directory the server writes to. |
| `build_cache.max_entry` | `100MiB` | Size cap of one entry. |
| `build_cache.max_size` | none | Size cap of the whole store on disk, for example `50GiB`. Over it the server deletes the least recently used entries until 85% of it is left. Unset or `0B`: no cap, only `silo apply` frees the store. |
| `gradle_ro_cache` | off | On a host: keep a read-only Gradle dependency cache (`GRADLE_RO_DEP_CACHE`) built from its Gradle homes. |
| `gradle_ro_cache.from` | none | Absolute globs of Gradle user homes (at least one). |
| `gradle_ro_cache.to` | none | Clean absolute directory the apply unit may write. It is added to the unit's writable roots. |

## fleet.yaml

The pool server's file. Beside the keys below, `defaults`, each group and each host take any `silo.yaml` key.

| key | meaning |
| --- | --- |
| `ui_projects` | GitLab groups and projects the web app may name, e.g. `[group-a, group-b/service]`. An entry matches that path and everything below it, on whole segments, in any case. Empty or missing: everything is shown. Other teams' jobs still take slots and places in line, without a name; their disk data shows as sizes without a name. A project whose path is not known counts as another team's. It covers the web app and `/api/v1/ui/`, not `/api/v1/hosts`, `/metrics` or alerts. |
| `gitlab_url` | The GitLab that job tokens are verified against (`GET <gitlab_url>/api/v4/job`). It must be an `http://` or `https://` URL. Without it every `silo memo` lookup misses and every record or build cache write is refused. Project ids on the pages also link to it. With `silo serve --gitlab-token-file` it is also asked, over https only, about the pipelines the runners took jobs of, and `auto_cancel` works through it. |
| `runner_pools` | Map of pool name to a list of runner names (the `runner_name` the runner journal logs). The CI speed section compares job times only inside a pool. A runner may be in one pool only. |
| `auto_cancel` | Cancel pipelines that do the work of another one, see [below](#canceling-redundant-pipelines). Missing: off. An unknown key in it is refused. |
| `auto_cancel.mode` | `off` (default), `observe` (say what would be canceled, cancel nothing) or `auto`. |
| `auto_cancel.same_commit_push_and_mr` | Cancel the push pipeline of a commit that also has an active merge request pipeline. Default `true`. |
| `auto_cancel.superseded_mr` | Cancel the older active pipelines of an open merge request and keep the newest. Default `true`. |
| `auto_cancel.protect_branches` | Branches whose pipelines are never canceled, as names or patterns, in any case. `*` stops at a `/`, but a pattern also covers what lies below a match: `release/*` protects `release/1/2`. Default `[main, master, dev, develop, "release/*", "prod*"]`; a list replaces it. The project's default branch is always protected. |
| `auto_cancel.protect_jobs` | Parts of job names, in any case. A pipeline with such a job that started, ended, is about to start or waits for a person is never canceled. Default `[deploy, release, publish, migrate]`; a list replaces it. |
| `auto_cancel.min_age_seconds` | A younger pipeline is left alone. Default 10; 0 means the default. |
| `defaults` | `silo.yaml` keys for every host. A host the file does not name gets `defaults` with `mode` forced to `observe`. |
| `groups` | Map of group name to a group entry. |
| `groups.NAME.hosts` | List of host names in the group; the other keys of the entry are `silo.yaml` keys for those hosts. |
| `hosts` | Map of host name to `silo.yaml` keys for that host. |
| `alerts` | Alert routing. |
| `alerts.routes` | List of routes. An alert goes to every route that matches it, and to one webhook once even if several routes name it. There is no route by default, so nothing is sent. |
| `alerts.routes[].match` | What the alert must match. Every field that is set must match; an empty match takes every alert. |
| `alerts.routes[].match.group` | A group of this file the alert's host belongs to. |
| `alerts.routes[].match.host` | A host name. |
| `alerts.routes[].match.level` | `warn` or `crit`. |
| `alerts.routes[].webhook` | URL that receives a JSON POST. |

Merge order for one host, lowest first: `defaults`, every group that lists the host (in the order the file lists
the groups), then its own entry under `hosts`. Maps merge key by key; lists and scalars replace, so a host's
`caches` list replaces the group's. `silo config show HOST` prints the result and its sha256.

The server reloads the file when it changes and never writes it. A file that does not parse, has an unknown key, or
does not validate for some host is refused: the server keeps serving the last good one and the pool page says
"fleet.yaml refused".

### Canceling redundant pipelines

With `auto_cancel` the pool server cancels pipelines that do the work of another one, without a change to any
`.gitlab-ci.yml`:

```yaml
auto_cancel:
  mode: observe          # look at what it would cancel first, then set auto
  protect_branches: [main, develop, "release/*", "hotfix/*"]
  protect_jobs: [deploy, release, publish, migrate, seed]
```

It needs `gitlab_url` and `silo serve --gitlab-token-file`. For `observe` a token with `read_api` is enough. `auto`
needs one with the `api` scope, of a user who may cancel pipelines in those projects: **such a token can change
everything that user can**, so give it to a bot user with the Developer role in only the projects concerned. When GitLab
refuses a cancel, nothing more is tried for 10 minutes.

Every 30 seconds it looks at the projects that have a pipeline going and whose jobs ran on these runners within the
week. Two kinds of pipelines are redundant:

- a `push` pipeline while a merge request pipeline of the exact same commit is active. A job that only the push pipeline
  has is then not run. A merged results pipeline runs on a commit of its own, so it never matches a push;
- a pipeline of an open merge request while a newer one of the same merge request is active.

Before it cancels one, Silo asks GitLab again about both, and leaves the pipeline alone when it

- runs for a tag, for the project's default branch or for a branch in `protect_branches` (for a merge request that is
  its source branch);
- was started by anything but a push or a merge request: a schedule, the web page, a trigger, the API, another pipeline;
- belongs to a merge train;
- has a job in `protect_jobs`, also in a child pipeline, that is not merely `created` or skipped;
- is younger than `min_age_seconds`;
- or when any of this could not be read.

Each pipeline is tried once. The mode and the lists are read before every look, so a change needs no restart, and while
`fleet.yaml` is refused nothing is canceled. The server logs `redundant_pipeline` for each one, with `dry_run` true in
`observe`. A job that starts in the moment between the last question and the cancel cannot be seen: GitLab has no way to
cancel a pipeline only if nothing in it changed.

### Alert webhook

The POST body is JSON with `event` (`firing` or `resolved`), `host`, `key`, `level`, `message`, a one-line `text`
and `time`. Each alert is sent once (state in `alerts-state.json` in the data directory, so a restart does not
repeat it); when it stops firing a `resolved` message is sent. A POST has a 10 second timeout and is retried 3
times (after 1, 3 and 9 seconds) on network errors, 5xx and 429. A webhook that fails a whole round is left alone
for 5 minutes. Failures show on the Hosts page (the webhook host only, never its path or token).

```yaml
alerts:
  routes:
    - match: {level: crit}
      webhook: https://chat.example.com/hooks/abc
    - match: {group: runners}
      webhook: https://chat.example.com/hooks/def
```
