# Deployment

Silo is one static binary and a few systemd units, installed by `deploy/install.sh`. There is no daemon on an
agent host: timers run a scan every 15 minutes, a cleanup check every 5 minutes and a pulse every minute. One host runs the pool server
(`silo serve`), which collects the scans, serves the dashboard and hands each host its config.

Requirements: Linux, systemd, `curl` for joining, Docker (optional; without it only directory caches and disks are
measured). The server hands out a linux/amd64 binary; build another architecture yourself.

## Build

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
  -ldflags "-X github.com/your-moon/silo/internal/version.Version=$(git describe --always --dirty)" \
  -o silo-linux-amd64 ./cmd/silo
```

## The pool server

From a checkout of this repository that has the built binary as `silo` in its root (next to `deploy/`), or with
`SILO_BIN` pointing at it:

```sh
sudo deploy/install.sh server --listen 192.0.2.10:4180 --listen 127.0.0.1:4180
```

This creates the `silo` system user and `/var/lib/silo` (mode 0750), installs the binary to `/usr/local/bin/silo`,
writes the units, makes `/etc/silo/enroll-token` (mode 0640 root:silo; a legacy shared push token only with `--legacy-token`), writes
`/etc/silo/serve.env`, starts `silo-serve.service`, waits for `/healthz`, and enrolls the server host itself. It
prints the join command at the end. A server with no `--listen` on a re-run keeps the listeners in `serve.env`.

The dashboard needs no token to read and the server speaks plain HTTP, so bind it to a private address and, if
people outside that network need it, put a reverse proxy with TLS in front. See [security.md](security.md).

Put the fleet file at `/etc/silo/fleet.yaml` on the server (see [configuration](configuration.md#fleetyaml) and
`examples/fleet.yaml`). The server reloads it when it changes and never writes it.

## Adding a host

On the new host, one command (any Linux/amd64 host with `curl` and systemd):

```sh
export SILO_ENROLL_TOKEN=...   # the content of /etc/silo/enroll-token on the server
curl -fsS http://SERVER:4180/install.sh | sudo --preserve-env=SILO_ENROLL_TOKEN sh -s -- agent
```

The token goes in the environment, never in an argument (an argument is visible in `ps` and shell history). The script downloads the server's own
binary (`GET /download/silo`, sha256 in the `X-Silo-Sha256` header, checked before anything is installed), asks the
server for this host's own token (`POST /api/v1/join`; the token is written to `/etc/silo/token`, never printed),
installs the units and starts the scan and cleanup timers. A wrong enroll token changes nothing on the host. The
server stores only a sha256 of each token (`DATA/hosts.json`); join is limited to 10 attempts a minute.

- The host appears on the page at its first scan, in observe mode until it is listed in `fleet.yaml`. Nothing is
  deleted until you add it to the fleet file.
- Joining a name that already joined is refused; add `--force` to rotate its token. A revoked host cannot re-join, not even with `--force`: run
  `sudo -u silo silo hosts delete NAME` on the server first.
- Re-run on a joined host (new binary from the server, units, sandbox roots recomputed from its fetched config):
  `curl -fsS http://SERVER:4180/install.sh | sudo sh -s -- agent`.
- `sudo -u silo silo hosts list` on the server shows joined hosts; `sudo -u silo silo hosts revoke NAME` stops a
  host's token at once.
- A host that pushes with the optional shared token (`/etc/silo/legacy-token`, accepted for hosts that have not
  joined) is marked "legacy token" on the page. `silo serve --no-legacy-token` (or `install.sh server
  --no-legacy-token`) turns it off once every host has joined.

## What is installed

| path | what |
| --- | --- |
| `/usr/local/bin/silo` | the binary (the previous one stays as `silo.prev` after a rollout) |
| `/etc/silo/silo.yaml` | the local fallback config and allow-list of what may be deleted; never overwritten once edited |
| `/etc/silo/token` | this host's own token, mode 0640 root:silo |
| `/etc/silo/{scan,apply,serve}.env` | the arguments of the units |
| `/etc/systemd/system/silo-scan.{service,timer}` | scan every 15 minutes, as the `silo` user with the `docker` and `systemd-journal` groups and `CAP_DAC_READ_SEARCH` (runner homes are mode 0700); writes only `/var/lib/silo`; niced and idle for I/O |
| `/etc/systemd/system/silo-pulse.{service,timer}` | the running jobs and the load, every minute, as the `silo` user with the `systemd-journal` group and no capability; writes only `/var/lib/silo` |
| `/etc/systemd/system/silo-apply.{service,timer}` | cleanup check every 5 minutes; see below |
| `/etc/systemd/system/silo-serve.service` | the pool server (server role only) |
| `/var/lib/silo/` | snapshots (`local/`), pool data (`pool/`) |

The cleanup unit may write only `/var/lib/silo` and the `clean: true` roots (`ReadWritePaths`, written by
`install.sh` from `silo apply --print-roots` into `/etc/systemd/system/silo-apply.service.d/roots.conf`). When the
fleet file adds a clean path the unit does not have yet, `apply` refuses to act under that root and the page shows
"clean root X not in the sandbox: re-run install.sh". Run the install command again on that host.

To pause cleanup: `sudo systemctl disable --now silo-apply.timer` (the scan keeps running), or `mode: paused` in
the fleet file. To resume: `sudo systemctl enable --now silo-apply.timer`. To stop one cache from being touched,
remove its `clean: true` and run the install command again.

`silo-db.service` (warm databases) is not installed by `install.sh`; see [db.md](db.md#deploying).

## Rollout

```sh
deploy/rollout.sh [--dry-run] ci-1 ci-2     # the first host is the canary
```

From your own machine: builds linux/amd64 with the version stamped, then per host in the order given: copy the
binary, run it there once (`silo version` must match), install it (the old one stays as `/usr/local/bin/silo.prev`),
restart `silo-serve` if the host runs it, run one scan, and check `/healthz` shows the host fresh. It stops at the
first failure, leaves later hosts alone and prints the undo command. It replaces the binary only: when a release adds
a unit (the changelog says so), run the install command on the host again. `sudo` asks for a password per host at a prompt
(read from your terminal, sent to `sudo -S` on stdin; never an argument, never written anywhere); a host where
`sudo -n` works is not asked. `SSH_JUMP=user@jump` (and `SSH_JUMP_HOSTS="ci-2"` to limit it) reaches hosts behind a
jump host. Roll the server host first: it hands out the binary that new hosts download.

## Uninstall

```sh
sudo deploy/uninstall.sh [--purge]
```

Stops and removes the units, the binary and `/etc/silo`. It keeps `/var/lib/silo` (scans, pool data) and the `silo`
user unless `--purge` (the user is removed only if `install.sh` created it).

## Environment variables

| variable | used by |
| --- | --- |
| `SILO_URL` | `silo memo` and the Gradle init script: the pool server URL in a job |
| `SILO_MEMO` | `silo memo`: `off` or `refresh` |
| `SILO_ENROLL_TOKEN` | `silo join`: the enroll token (never an argument) |
| `SILO_DB_HOST`, `SILO_DB_SOCKET`, `SILO_DB_LEASE` | `silo db` |
| `SILO_ENV` | `silo serve`: the `env` field of its JSON log lines (default `unknown`) |
| `SILO_BIN` | `install.sh`: use this binary instead of the one next to the script or the server's |
