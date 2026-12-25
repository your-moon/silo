# Security

Silo deletes files as a privileged service and runs a small HTTP server that holds tokens. This page lists what it
trusts, what protects what, and what you must do yourself. Report a vulnerability as described in
[SECURITY.md](../SECURITY.md).

## What can delete

Only `silo apply --yes`, run by `silo-apply.timer` as the `silo` user. It can delete:

- the children of a directory the **local** `/etc/silo/silo.yaml` marks `clean: true`, and only the idle parts of
  it when `evict` is set,
- Docker runner cache volumes, anonymous volumes and volumes matching `apply.volumes`,
- Docker images that are unused and not under a `keep` rule, and old build cache.

Layers that limit it:

1. **The local file is the allow-list.** The central `fleet.yaml` can only narrow it. A server that is compromised,
   or a fleet file with a mistake, cannot add a `clean: true` path, a volume pattern or turn Docker off; each such
   key is ignored and shown on the page. A missing local file means no `clean: true` path and no volume pattern is
   allowed; Docker eviction stays on unless the local file turns it off. See
   [concepts](concepts.md#config-trust).
2. **The systemd sandbox.** The apply unit has `ProtectSystem=strict` and may write only `/var/lib/silo` and the
   `clean: true` roots, and has only `CAP_DAC_OVERRIDE`, `CAP_DAC_READ_SEARCH` and `CAP_FOWNER`. This limits file
   system writes only. The unit also runs with the `docker` group (it needs the Docker API to evict volumes and
   images), and access to the Docker socket is **root-equivalent**: whoever controls the process can start a
   privileged container. If that is too much for your hosts, put a socket proxy that allows only the calls Silo
   makes (`GET /system/df`, `GET /containers/json`, volume and image deletes) in front of the Docker socket and point
   `DOCKER_HOST` at it in the apply unit.
3. **Rails in the code.** Nothing used or written in the last 2 hours, nothing in use by a container (including
   bind mounts), nothing with an unknown owner, `--max-delete` per run, no crossing mounts, symlinks removed and
   never followed, the directory of a cache entry itself never removed.
4. **Modes.** `observe` and `paused` stop deletion per host or for the whole fleet from `fleet.yaml`.

## The pool server

`silo serve` speaks **plain HTTP**. It has no TLS and no user accounts.

| route | who may call it |
| --- | --- |
| `GET /`, `/hosts/<host>`, `/api/v1/hosts`, `/api/v1/cache-stats`, `/api/v1/pressure`, `/metrics`, `/healthz` | anyone who can reach the port. These show host names, disk usage, cache sizes, project paths, Prometheus metrics, job durations, live host CPU/memory/I/O pressure, the hardware and load of a host and the names of its busiest programs (never their arguments). |
| `GET /install.sh`, `/deploy/<unit>`, `/download/silo` | anyone who can reach the port. The binary comes with a sha256 header that the installer checks, but the header comes from the same server, so this protects against a bad download, not against a hostile network. |
| `POST /api/v1/join` | anyone with the **enroll token**; rate-limited to 10 attempts a minute. Gives the caller its own host token. |
| `POST /api/v1/snapshots`, `POST /api/v1/pulse`, `GET /api/v1/config/<host>` | a **host token**, for that host only. A host cannot push as, or fetch the config of, another host. |
| `GET\|POST /api/v1/memo/<key>`, `GET\|HEAD\|PUT /gradle/cache/<key>`, `GET\|HEAD\|PUT /go/cache/<key>` | a GitLab **job token**, verified with GitLab. |

The scan reads `/etc/gitlab-runner/config.toml`, which also holds the runners' tokens. It keeps `concurrent` and each
runner's `name`, `limit` and `executor`; nothing else of the file is stored, logged or sent.

Host tokens are stored only as a sha256 in `DATA/hosts.json`. `silo hosts revoke NAME` makes a host's token fail
at once. Tokens are never printed or passed as arguments (`SILO_ENROLL_TOKEN` and token files are used instead).

What you must do:

- **Bind it to a private address** (`--listen 192.0.2.10:4180`), or firewall the port. Anyone who can reach it can
  read the dashboard and download the installer.
- **Terminate TLS in front of it** if tokens or the dashboard cross a network you do not trust. The server itself
  speaks plain HTTP only, so run it on a trusted network or behind a TLS-terminating proxy; without TLS a host
  token, an enroll token or a job token can be read from the wire.
- **Protect `/etc/silo/enroll-token`** (mode 0640 root:silo). Whoever has it can enroll hosts. The server reads the file on
  every join, so rotating it is a file edit.
- **Rotate the enroll token when you revoke a host**: `silo hosts revoke NAME` stops that host's own token, but
  anyone who still holds the enroll token can join again under a new name. Write a new random value to
  `/etc/silo/enroll-token`; the server reads it on every join.
- **Pass join tokens in the environment or on stdin, never as arguments.** An argument shows up in `ps` and in shell
  history. `install.sh` takes the token from `SILO_ENROLL_TOKEN` when it runs as `agent`:

  ```sh
  export SILO_ENROLL_TOKEN=...   # the content of /etc/silo/enroll-token on the server
  curl -fsS http://SERVER:4180/install.sh | sudo --preserve-env=SILO_ENROLL_TOKEN sh -s -- agent
  ```
- Turn off the legacy shared token with `--no-legacy-token` once every host has joined.

## The GitLab reading token

`silo serve --gitlab-token-file FILE` is optional. Without it Silo asks GitLab nothing about pipelines or jobs.

With it Silo asks for:

- each pipeline its runners took a job of, with its jobs and merge request (REST);
- the projects with activity in the last 48 hours (REST);
- the `pending` jobs of those projects, with their tags, pipeline, merge request title and the display name of who
  started it (GraphQL, [which jobs wait](concepts.md#which-jobs-wait)).

**Every project the token can see is included**, also one whose jobs never reached your runners.

- **Give it `read_api` and nothing more** unless you opt into `auto_cancel.mode: auto` in `fleet.yaml`. Best as a token
  of a bot user or a group that sees only the projects your runners serve. By default (and in `auto_cancel.mode: observe`),
  Silo only reads: `GET` requests, and GraphQL queries, which GitLab takes as a `POST` to `/api/graphql`. When
  `auto_cancel.mode: auto` is explicitly enabled, Silo also calls `POST /api/v4/projects/:id/pipelines/:id/cancel` on
  redundant pipelines (which requires the `api` scope; a `read_api` token fails with 403 and backs off for 10 minutes).
  It sends all requests to `gitlab_url` only, over https (or to localhost), and follows no redirect.
- Keep the file at mode 0640 root:silo. On a host whose CI jobs may use Docker, a job can read any file of that host:
  run the pool server on another machine, or accept that such a job can read what the token can.
- The answers are kept in `DATA/gitlab.json`: titles of merge requests and commits, branches, job names, results, and
  the display name of who started each pipeline. No user name or email address is kept.
- **Titles, branches and those names then show to everyone who can open the dashboard**, which has no login, whatever their rights
  in GitLab are.

## Job-token verification

`silo memo` and the Gradle build cache identify the calling project by asking GitLab.

- The server sends the token to `GET <gitlab_url>/api/v4/job` with the `JOB-TOKEN` header, and **only** to the
  `gitlab_url` configured in `fleet.yaml`. The token is never logged or stored; a verified token is remembered for
  an hour, keyed by its hash.
- The job must be running. The project id comes from GitLab's answer, never from the client. Records and cache
  entries are stored under that verified id, so a project reads and writes only its own.
- A lookup that carries `Silo-Project-Id` is answered from that project's records before GitLab has answered. This
  is safe because the key is a sha256 of the step's inputs and cannot be guessed without them, and a claim that
  GitLab then refutes leaves one log line and nothing else. Writes always wait for verification.
- If `gitlab_url` is not set, GitLab is down or the token is refused, reads miss and writes are refused. There is
  no other credential.
- Trust in GitLab: if GitLab says a token belongs to a project, Silo believes it. Anyone who can run a job in a
  project can write memo records and build cache entries for that project. A memo record can make a step of that
  project be skipped, so use `silo memo` only for steps whose skipping is acceptable (see
  [memo.md](memo.md#what-must-be-in-the-key)); do not use it to skip a deploy. The Gradle build cache has the
  usual build cache property: anyone who can push can poison the project's own cache, so treat entries as trusted
  only within a project.

## Warm databases

The database engine listens on `127.0.0.1` and the Docker bridge only, never the LAN. The lease socket's group is
the whole access control, and the password is given to whoever can connect: it is the superuser of a throwaway
engine with `fsync` off. Do not put anything you need to keep in it. See
[db.md](db.md#who-may-lease-and-how-a-job-reaches-the-engine).

## What goes over the wire

Snapshots contain host names, mount points, cache and image names, owners and project paths, sizes and times, job
ids and durations (never job output, variables or tokens). Alert webhooks receive host, key, level and a one-line
message. The Hosts page shows the webhook host of a failing alert route, never its path or token.
