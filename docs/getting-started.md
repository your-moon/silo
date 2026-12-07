# Getting started

This takes about five minutes: build the binary, look at one host, do a dry run of the cleanup, then start a pool
server and join a host to it.

You need Go 1.25 or newer to build. The scan, plan, report and alerts commands run on Linux and macOS;
`silo apply` (the part that deletes) and the pool installer are Linux only. The commands below were run on a
laptop (scan, plan, report, serve, join) and in a Linux container (apply).

## 1. Build

```sh
git clone https://github.com/your-moon/silo.git
cd silo
go build -o silo ./cmd/silo
./silo version
```

A static Linux binary for your servers:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o silo-linux-amd64 ./cmd/silo
```

## 2. Look at one host

Make two small cache directories and describe them in a config. This stands in for a real runner cache such as a
Go build cache or a Gradle home. `docker: false` keeps the demo to those directories; leave it out on a real CI
host so images, volumes and BuildKit are measured too.

```sh
mkdir -p demo/go-build demo/npm
for i in 1 2 3; do dd if=/dev/zero of=demo/go-build/f$i bs=1048576 count=20 2>/dev/null; done
dd if=/dev/zero of=demo/npm/pkg bs=1048576 count=10 2>/dev/null
touch -t 202001010000 demo/go-build/f1 demo/go-build/f2 demo/npm/pkg     # make three files old (works on Linux and macOS)

cat > silo.yaml <<EOF
docker: false
caches:
  - {name: go-build, path: $PWD/demo/go-build, owner: ci-shared, kind: job-cache, clean: true, evict: files}
  - {name: npm, path: $PWD/demo/npm, owner: ci-shared, kind: job-cache, clean: true}
EOF

./silo scan --config silo.yaml --state-dir state
```

The scan prints each disk and the caches on it:

```
/data (ext4)  4.7 GiB used of 452.1 GiB, 424.4 GiB free, 1%
ITEM      KIND           OWNER      SIZE      LAST USED  VS PREV  VS 7D
go-build  dir/job-cache  ci-shared  60.0 MiB  <1m        -        -
npm       dir/job-cache  ci-shared  10.0 MiB  <1m        -        -
```

`--state-dir state` keeps this demo out of `/var/lib/silo`. Growth columns fill in from the second scan.
`clean: true` marks a directory that `silo apply` may empty; `evict: files` makes it free the files idle longest
first instead of emptying the directory.

## 3. Plan, then a dry run

A healthy disk needs nothing, so ask for a plan against an impossible 1% cap to see what Silo would pick:

```sh
./silo plan --config silo.yaml --state-dir state --target-used 1 --disk /     # the mount point that holds demo/
```

```
  #  RECLAIM   WOULD EVICT                   OWNER      WHY THIS ONE                                   COST TO NEXT BUILD
  1  40.0 MiB  go-build (units idle >= 30d)  ci-shared  units idle >= 30d, 40.0 MiB, costly to refill  cold rebuild of go-build cache (40.0 MiB recompiled or re-downloaded)
  protected: 1 items, 10.0 MiB (recent 10.0 MiB)
    10.0 MiB  npm  written <1m ago, inside protect-recent
```

`--disk /` is the mount point that holds `demo/`: on Linux `df -P . | tail -1` names it, on macOS it is `/`. (Leave
`--disk` out to plan every disk.) Two files were old enough to pick. The third was written a moment ago, and `npm` is protected because the scan
sees it as written a moment ago (the demo directory was just created; real caches carry real ages). Anything used
in the last 2 hours is protected. `plan` executes nothing. `silo apply` without `--yes` is the dry run that re-checks the pick against the
disk right now:

```sh
./silo apply --config silo.yaml --state-dir state --target-used 1
```

```
pick     go-build: units idle >= 30d, 40.0 MiB, costly to refill
dry run (nothing is changed); add --yes to act
dry-run  evict files idle >= 30d from /data/demo/go-build
dry run: 1 actions would run, 0 skipped by the re-check
```

Then, on Linux, to delete:

```sh
./silo apply --config silo.yaml --state-dir state --target-used 1 --yes
```

```
done     evict files idle >= 30d from /data/demo/go-build
1 done, 0 skipped, 0 failed, about 40.0 MiB freed (planned sizes)
```

Only `f3` is left in `go-build`. In normal use you do not pass `--target-used`: cleanup acts only when free space
falls below the disk's headroom (see [concepts](concepts.md#headroom)).

Other read-only views of the same scan:

```sh
./silo report --config silo.yaml --state-dir state --out report.html     # one self-contained HTML page
./silo alerts --config silo.yaml --state-dir state                       # exit 1 if any alert is critical
```

## 4. Start a pool server

On the machine that will collect scans (here the same one), with an enroll token that lets hosts join:

```sh
head -c 24 /dev/urandom | base64 | tr -d '=/+\n' > enroll-token
./silo serve --listen 127.0.0.1:4180 --data ./pool --enroll-token-file enroll-token
```

In another terminal:

```sh
curl -fsS http://127.0.0.1:4180/healthz
SILO_ENROLL_TOKEN=$(cat enroll-token) ./silo join --server http://127.0.0.1:4180 --token-file ./token
./silo scan --server http://127.0.0.1:4180 --token-file ./token --config silo.yaml --state-dir state
./silo hosts list --data ./pool
```

`join` stores this host's own token in `./token`. `scan --server` fetches the host's config from the server (falling
back to `--config`), scans, and pushes the snapshot. Open `http://127.0.0.1:4180/` for the fleet page and
`/hosts/<name>` for one host. A host the server's `fleet.yaml` does not list runs in observe mode: it never
deletes.

## 5. Install for real

On a Linux server, from a checkout with the built binary, `deploy/install.sh` installs the pool server with its
units and timers; every other host joins with one `curl ... | sudo --preserve-env=SILO_ENROLL_TOKEN sh -s -- agent` line. See
[deployment](deployment.md). Describe your hosts in `fleet.yaml` ([configuration](configuration.md)), starting
from `examples/fleet.yaml`, and leave new hosts in `mode: observe` until you have read a few days of "would evict"
lines.

Not run for this guide: `install.sh`, the systemd units and `rollout.sh` (they need a Linux host with systemd).
