# Concepts

This page explains how Silo decides what to measure, what to remove and when. Flags and keys are in the
[command reference](cli.md) and the [configuration reference](configuration.md).

## Measure, plan, apply

Silo works in three separate steps, each a different command.

1. **Scan** (`silo scan`, every 15 minutes) measures every real mount, the directory caches named in the config,
   and Docker images, volumes and BuildKit cache. It writes one snapshot.
2. **Plan** (`silo plan`, and the same code on the pool page) reads the latest snapshot and, for each disk below its
   headroom, ranks the candidates and picks the least valuable bytes until the disk is back above it.
3. **Apply** (`silo apply --yes`, every 5 minutes) re-measures the picked directories, drops anything used since
   the plan, and deletes.

Only apply deletes. The page, `plan`, `report` and `alerts` never do. Warm cache is what makes CI fast, so nothing
is emptied to be tidy: apply uses the disk up to a safe headroom and acts only when free space drops below it.

`silo apply`, `silo plan` and the pool pages build their plan through one policy (`apply.Policy`): measure-only
entries, excluded children, shared services, volumes that may hold data, keep rules and clean roots the unit's
sandbox cannot write are refused the same way everywhere. A page never prints a raw `rm`; it says what would be
evicted and why.

## Headroom

Per disk, headroom is `max(min_free, 1.5 x burst)`.

- `min_free` is the `disks` line of the config, default the larger of 10GiB and 5% of the disk.
- Burst is the largest rise of used bytes between two scans at most 30 minutes apart in the last 7 days. The scan
  records it on each disk; it is 0 without history.
- A headroom is never more than half the disk.

Apply acts on a disk only when free space is below its headroom, and then frees until free space is at least
headroom plus hysteresis, where hysteresis is `max(5GiB, headroom / 4)`. Data used in the last 24 hours goes only
to reach the headroom itself (plus 1 GiB), never for the hysteresis: that margin is not worth a cold build. A disk at
or above its headroom is left alone. `--target-used PCT` is an optional hard cap on used percentage and is off in the timer.

When every disk is above its headroom a run is `statfs` plus reading the newest snapshot: no lock, no walk, no
Docker call, well under a second, one log line.

## Value order

Candidates are ranked, highest first:

1. Orphans: dangling volumes, untagged images, build cache never reused.
2. Items of owners over a budget marked `enforce: true`.
3. Everything else by score, `idle_hours / weight`: staleness per unit of refill cost.
4. Last, whole-directory entries on a `noatime` mount, whose last use is unknown.

Size is not in the score, because a big cache is not a better victim for being big (it is the costliest to refill
and often the hottest). Size only decides how many candidates are taken until the need is met.

Weights are the cost to refill: runner checkouts 0.5 (a git fetch), images 1 (a LAN mirror), proxies 2, job and
compiler caches 4, BuildKit records `4 x log2(2 + usage_count)`. Override them with `weights`. Every pick prints
its reason, for example `idle 9d, 12.0 GiB, cheap to refill`.

Never proposed: `keep` rules, anything in use by a container, unreadable directories, shared BuildKit records,
unknown owners, and anything used within `--protect-recent`. "Last used" is evidence, never a creation date:
BuildKit's own record, the newest container that used an image or volume, the last scan that saw it in use, the
newest file write for directories. With no evidence yet an item is not proposed.

## Evicting parts of a cache

A `clean: true` entry normally empties the whole directory. Set `evict` to free it in parts, oldest first:

- `children`: each direct child is a unit, used when its newest file was written.
- `files`: each regular file is a unit by its own mtime. Right for Go build caches, where Go refreshes mtime on use.
- `checkouts`: a unit is a directory that contains `.git`, found anywhere under the path (runner builds are
  `builds/<token>/<slot>/<namespace...>/<project>` and namespaces nest). Files outside every checkout are measured
  and never deleted. Namespace directories a deletion leaves empty are removed; the directories directly under
  the cache path (the slots) stay.
- `gradle`: each item is a Gradle user home, evicted by unit. See [build-cache.md](build-cache.md#gradle-home-eviction).

For a glob entry, `evict_match` limits the mode to matches whose base name fits; the others stay whole.

The scan records, in the same walk, how many bytes are idle for at least 2h, 1d, 3d, 7d, 14d and 30d (cumulative).
The plan offers these buckets oldest first and picks only what the need requires. The "written recently"
protection does not apply to such an entry (a hot Go cache is always written recently); every unit younger than
`--protect-recent` is protected instead. Apply re-walks the directory when it acts and deletes only units older
than the cutoff measured then. Mounts below and symlinks are never crossed or followed.

## Budgets

A budget is information unless its line says `enforce: true`. Without it the page shows the owner's total against
the number as "budget (not enforced)" and nothing else happens. With `enforce: true`, an owner above its budget
gets its items ranked first when a disk is short, a warning alert, and `--budgets` adds that owner's own least
recently used items to the plan. Other owners' items are never proposed for it. Enforce a budget only when someone
has chosen the number.

## What apply may delete

- Directories: the children of a cache entry marked `clean: true` (or, with `evict: files`, `checkouts` or
  `gradle`, only its idle parts). The directory itself, its mode and owner stay. Symlinks are removed, never
  followed. A directory with another filesystem mounted below it is refused.
- Docker volumes: runner cache volumes (`runner-*-project-*-cache-*`), anonymous volumes (64 hex characters) and
  volumes whose name matches a regex under `apply.volumes`.
- Docker images that are not in use and not under a `keep` rule, and the Docker build cache older than the picked
  records.

What it never deletes: any other named volume (the log says "named volume may hold data; list it under
apply.volumes to allow"), anything outside a `clean: true` entry (disk images, swap and the shared proxies are
measure only), the shared BuildKit state, anything in use by a container (including a directory a running
container has bind-mounted), anything written or used in the last 2 hours, `keep` rules, and items whose owner or
last use is unknown.

Safety rails: `--max-delete` (default 50GiB) caps one run; a lock file in the state directory keeps scan and
apply from overlapping (the second waits up to 2 minutes, then exits 0); the apply unit runs as the `silo` user
with only `CAP_DAC_OVERRIDE`, `CAP_DAC_READ_SEARCH` and `CAP_FOWNER`, `ProtectSystem=strict`, and
`ReadWritePaths` limited to `/var/lib/silo` and the `clean: true` roots. That limits file system writes only: the
unit runs with the `docker` group, which is root-equivalent through the Docker API, so use a Docker socket proxy
if that is too much trust (see [security](security.md#what-can-delete)).

## Config trust

The host's own `/etc/silo/silo.yaml` is the allow-list of what apply may ever delete. The central config
(`fleet.yaml`) can only narrow it. Any key that would widen deletion is limited to what the local file allows;
each such key is ignored and shown on the page as a warning.

- `caches[].clean: true` takes effect only when the local file lists the same path as `clean: true`.
- `caches[].evict` and `evict_match`: when the local entry sets a mode other than `whole`, it wins.
- `caches[].exclude`: both the server's and the local rule apply.
- `apply.volumes`: only the patterns the local file lists too.
- `keep`: the union; a local keep rule is never dropped.
- `docker: false` in the local file stays false.
- `mode`: the more cautious of the two (paused over observe over auto).

A missing or unreadable local file is an empty allow-list: the server can then change nothing that deletes.
Budgets, weights, owners, services and scan settings cannot delete anything and are the server's to set.

Every scan and apply starts with `GET /api/v1/config/HOST` (the host's own token, 2 second timeout) and validates
the answer strictly (unknown keys are errors; the sha256 header must match the body). The last good copy is kept in
the state directory (`config-last-good.yaml`) and used when the server is down or sends something invalid, then
the local file. The scan reports which one it used (`server`, `last-good`, `local`).

## Modes

`mode: auto | observe | paused`, at any level of the fleet file.

- `auto` (default): cleanup as described above.
- `observe`: apply plans and re-checks every cycle and logs `would evict <action>`; nothing is deleted. Scans, the
  page and alerts work as usual. A new host that `fleet.yaml` does not list is in observe mode until it is listed.
- `paused`: apply exits at once. Put `mode: paused` under `defaults` and every listed host that does not set its
  own mode is paused.

## No-atime mounts

The scan records each mount's atime mode. On a `noatime` mount a read never moves a file's atime, so a cache that
is only read looks as old as its last write. A directory emptied whole on such a mount is flagged "last use unknown
(noatime)" and ranks after every item whose last use is known.

## Hosts that share hardware

A guest's disk is a file on another host's disk, so both hosts compete for the same bytes and I/O queue.

- Storage topology: a host that runs libvirt guests records each guest disk file it can see (path, virtual size,
  allocated bytes, domain UUID, read from `/etc/libvirt/qemu/*.xml`). A guest records its own UUID. The server joins
  them. If the scan user cannot read the XML, list the files in the backing host's `guests` key.
- Guest growth: for a disk that holds guest disk files, Silo works out what the guests may still take and raises
  an alert when free space is below the disk's own reserve plus that growth. `guest_headroom: true` also reserves
  it.
- Shared I/O pressure: every config fetch carries the host's own pressure; a guest's walk back-off reacts to the
  larger of its own and its backing host's reading.
- Shared services: `services` names registry mirrors, proxies and BuildKit with the host that measures them and
  who they serve. They are measure only and have their own table on the pool page.

## History and forecasts

Snapshots are kept for 7 days, then one per hour until 14 days, then one per day until `--keep-days`. The newest is
never removed. They are stored gzipped (`scan-<time>.json.gz`).

Growth rates are a least-squares fit over every scan in the window (24 hours, 7 days). Days until full needs at
least 3 scans in the 7 day window and a growing disk; otherwise it shows `none`.

A directory not due (`every`), or due while the disk is busy or the walk budget is spent, keeps its last measured
size; the report shows "as of 3h ago" and the reason. The first measurement is always walked. Reused sizes are not
counted as new points in growth rates.

## Alerts

Agents only compute alerts; the pool server sends them. Defaults: a disk at or above 85% (warn) or 95% (crit),
fewer than 7 days until full at the 7 day rate, an owner over an enforced budget, a scan older than three
intervals, a partial scan, a failed cleanup action (for 24 hours), a config that was refused or is not from the
server. Routing is `alerts.routes` in `fleet.yaml`; see [configuration](configuration.md#alert-webhook).
`silo alerts` exits 1 when any alert is critical.

## Cleanup records

Every `silo apply --yes` writes `last-check.json` in the state directory whichever way it exits: `ok`, `evicted`,
`observe`, `paused`, `below` (a disk is below its reserve and the plan had nothing apply may evict) or `error`. A
run that deleted or failed at something also writes `last-apply.json` and `evictions.json`; the next scan carries
them, so the host page shows when it last checked, what was deleted and per disk its free space against the
headroom. Each action is also one JSON line in `/var/lib/silo/local/apply-<time>.log` and in
`journalctl -u silo-apply`.

## Push backlog and server time

An agent that could not push keeps its snapshots. Each run records in `pushed-through` the scan time of the newest
snapshot the server has, and the next successful push sends everything after it, oldest first, at most 200 per run,
marked with `X-Silo-Replay`. Sending stops at the first failure; a snapshot the server refuses as malformed (400,
413, 422) is skipped.

The server writes `received_at` into every snapshot when it arrives and ignores whatever the agent put there, so a
host with a wrong clock is not shown stale or fresh by mistake. If a live push's scan time differs from the receive
time by more than 5 minutes, the pages flag the clock.

## The pages

The pool server serves a small web app. It is read only: nothing on it can delete.

- **Pipelines** (`/`): whether a job would start now, what runs, [which jobs wait](#which-jobs-wait), and one line per change of the last 7 days: how long it
  waited and how long it took. With `--gitlab-token-file` a change is
  [a merge request with all its pipelines](#what-gitlab-adds); without it every pipeline is a line of its own. Open a
  line for the reason it took as long as it did, its jobs on a time axis, and [who was in line around it](#why-a-job-waited);
  the slots one by one, and what the CPU and memory of its servers did meanwhile, are one press further (`J` and `K` go to the next and the previous
  one, `Esc` closes). Search by project path, pipeline or job id, and with GitLab by title, branch, job name or `!12`
  (`/`); order by newest, slowest or longest wait. The address keeps all of it, so a link to one pipeline can be shared.
- **Queue** (`/queue`): the time all jobs waited and ran in every hour of the last 7 days (press an hour to list what
  waited or ran in it), then one dot per hour for each runner, bigger the longer jobs waited (the p90 wait: one job in
  ten waited longer), and the projects whose jobs waited most.
- **Job times** (`/jobs`): run times per project and runner pool, skipped steps, the build cache.
- **Caches** (`/caches`): where each project's checkouts and caches are kept, the same cache on several hosts,
  pre-warmed base images, warm databases. "Cold" is flagged only when a host ran the project in the window through a
  runner that would keep that kind of cache, kept none, and another host in the same pool kept some.
- **Servers** (`/hosts`): each server now: the last hour of its slots, CPU, memory, [pressure](#the-load-of-a-server) over
  the last hour, day or week, and the programs that use it. Below that the disks, one line per host, sorted by how soon it needs you: hosts with a critical alert first, then the
  lowest days until full, then the lowest free space against the headroom, then the name. `/hosts?group=NAME&q=text`
  filters by group and host name. `/hosts/<host>` is one host with disks, alerts, owners against budget, top items,
  fastest growers, orphans and the plan.

The app needs JavaScript and loads nothing from other servers. `silo report` writes the same view of one host as
a single file without any script. `/healthz`, `/metrics` and `/api/v1/hosts` are for tools; the JSON under
`/api/v1/ui/` is made for the app and may change with any release.

### Waiting and running time

A pipeline's clock is split so that every second counts once: *running* while at least one of its jobs ran, *waiting*
while none ran and at least one was queued, *nothing to run* otherwise (a manual step, a later retry, or a job on a
runner Silo does not see). Its length is running plus waiting. Two jobs that waited side by side count once.

The wait of a job is what the runner logs when it takes the job (`time_in_queue_seconds`). What the pages cannot know:

- Jobs still queued are known to GitLab only. The runner says how many there were each time it takes one;
  [which they are](#which-jobs-wait) needs a GitLab token.
- A host that sends no pulse (an older agent) shows a job after it ended and the host was scanned, so up to 15 minutes
  late.
- Jobs recorded by a Silo version that did not read the wait yet have none, and the pages say "not recorded" for them.
  To fill in the last 7 days after an upgrade, move `/var/lib/silo/local/journal.cursor` away on the runner host: the
  next scan reads the journal again and counts no job twice.
- The runner logs no job name or stage, so without a GitLab token jobs are shown by id, linked to GitLab when
  `gitlab_url` is set.

### What GitLab adds

A runner's log knows a job by its number. With `silo serve --gitlab-token-file` the server also asks GitLab, about each
pipeline until it has ended, for its branch, commit, merge request, result, job names and who started it. Then:

- The pipelines of a merge request are one change, and so is the pipeline that runs after its merge, found by its
  commit. Pipelines of one commit without a merge request are one change too. Scheduled pipelines stay apart.
- A change *waited* while at least one of its pipelines only waited, and every such second counts once.
- The result is GitLab's: a pipeline in which only jobs with `allow_failure` failed has passed, a canceled one is not
  failed. One whose next job no runner took yet is *in line*, and the page
  names the tags a runner needs for it.
- "Ran the same commit at the same time" names pipelines of one commit that overlapped and ran a job of the same name. The
  slot time given is that of the shorter copies. A pipeline started again after the first had ended is not counted.

If GitLab does not answer, the page says so and shows what the runners know.

### Which jobs wait

With a GitLab token the first page lists the jobs no runner has taken yet, a row per pipeline, under the running slots:
the merge request or branch, the project, who started it, the job names, how long they have waited, and what for.
The headline counts those jobs.

- **Jobs that will never start** come first: GitLab marks a job *stuck* when no runner that is online takes its tags.
  They are counted apart ("24 jobs waiting, 3 will never start").
- **The others wait for a free slot** on the servers that have run a job with the same tags (first those that ran such
  a job of the same project). GitLab does not tell a `read_api` token a runner's tags, so a server that has not yet run
  such a job is not named.
- "Queued before it" counts older waiting jobs that can go to one of the same servers. GitLab does not promise that
  order: a shared runner shares its slots between projects.

GitLab names the `pending` jobs of one project per request, so the server asks project by project, four at a time.
Every 25 seconds it lists the projects with activity in the last 48 hours (the 100 most recent ones) and asks about 30
of them: first every one where a job waits or a pipeline is still going, then the others in turns, so that all are
asked within about two minutes (longer when many are busy). The first round after a start asks all of them. At most
200 jobs are read per project.

The list puts together the last answer of every project, so a job in a quiet project may take those two minutes to
show. A project that cannot be asked keeps its answer for five minutes. "GitLab asked" is the age of the oldest answer
on the list. The answers are not written to disk. If GitLab has answered nothing for two minutes, or there is no token,
the page keeps the runners' count and says that the names are unknown, with GitLab's own words when it refused.

### Why a job waited

A `gitlab-runner` takes a job while fewer than its `concurrent` jobs run on the host, and fewer than the runner's own
`limit` on that runner. For a job that waited 10 seconds or more, the page lays the other jobs of the host over the
wait, a row per slot, and says which of the two was reached and for how long. "Got a slot first" counts the jobs that
started in the meantime; "queued after this one" are those of them that GitLab got later: on shared runners it favours
projects with fewer running jobs. Up to 10 seconds between two jobs count as taken, because a runner asks for the next
one only every few seconds. If a slot stood free for longer the page says so, and that the runner's log gives no
reason; it does not guess one.

`concurrent` is what the runner logs with every job. A runner's `limit` is read by the scan from
`/etc/gitlab-runner/config.toml`.

Above the slots an open pipeline names its neighbours. *Ahead of it* are the pipelines that held a slot of the host while
one of its jobs waited, *behind it* the ones that waited while one of its jobs ran, each with how long that was; less
than 10 seconds is left out. A job is known only once a runner took it, so more may stand behind a pipeline that still
runs.

### The load of a server

Every minute `silo pulse` reads the kernel's running totals and stores the difference, so a figure is the true average
of its minute. *CPU* is of all cores together. *Waiting for CPU* and *waiting for disk* are the kernel's pressure
figures (`/proc/pressure`, "some"): the share of the time in which at least one task stood still for want of a core or
of the disk. A CPU at 100% with little waiting is well used; from 40% waiting on, jobs run slower than the machine
could run them, and the page says so. Then a second runner slot makes every job slower, and more cores help.

Programs are listed by the kernel's name for them, never with their arguments. One that began and ended between two
pulses is not seen.

Job durations come from the runner's journal: each scan reads new `Job succeeded`, `Job failed` and `Added job to
processing list` lines of `journalctl -u gitlab-runner` and keeps the jobs 30 days in `jobs.json.gz` (the scan unit
has the `systemd-journal` group for this). Runner pools are declared in `fleet.yaml` (`runner_pools`); times are
compared only inside one pool, and a "slower on X" note needs at least 10 passing jobs on both runners and a p50 at
least twice and 10 seconds above the other's.

## Pre-warming base images

With `prewarm.images` set, at the end of an apply cycle that found nothing to evict, and only then, apply checks
every disk against its headroom plus hysteresis and the I/O pressure. If all pass, it pulls the first configured
image that is missing, at most one per cycle, through the Docker daemon (so through its registry mirror). A failed
pull is logged and recorded, never fails the cycle. Observe mode and dry runs log `would pull`.
