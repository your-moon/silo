# FAQ

**Will it delete something I need?**
Only inside directories you marked `clean: true` in the host's own `silo.yaml`, plus unused Docker images and
runner cache volumes. It never touches anything written or used in the last 2 hours, anything a running container
uses, or anything whose owner or last use it cannot tell. Start every host in `mode: observe`: it logs `would evict`
lines and deletes nothing. See [security](security.md#what-can-delete).

**Why does it not delete at 80% used, like a cron job would?**
Because a full-looking disk is not a problem and an empty cache is. Silo keeps a headroom of free space (the larger
of your `min_free` and 1.5 times the biggest recent burst) and acts only below it, evicting the least valuable
bytes first and no more than needed. See [concepts](concepts.md#headroom).

**How does it decide what is valuable?**
Idle time divided by the cost to refill (a git checkout is cheap, a compiler cache is not), with orphans first and
enforced budgets ranked ahead. Size is not part of the score. See [concepts](concepts.md#value-order).

**It does not know an item's last use. What happens?**
Docker volumes and images have no last-used time, so Silo learns it by scanning repeatedly. Until it has evidence an
item is not proposed. `--include-unknown` allows items whose *owner* is unknown; it does not invent a last use.

**Do I need Docker?**
No. Without it Silo measures disks and directory caches. With it, Silo also measures images, volumes and BuildKit
cache through the Engine API, falling back to the `docker` CLI (rounded sizes) when the socket is not readable.

**Do I need GitLab?**
For `silo memo` and the build cache, yes: they identify the project with a GitLab job token. Scanning, planning,
cleanup, the pool page and `silo db` do not need GitLab. The runner journal reading (job durations on the page)
assumes `gitlab-runner` logs to systemd's journal. Other CI systems have not been tried.

**Does it run on macOS or Windows?**
`scan`, `plan`, `report`, `alerts`, `serve` and `join` ran on macOS in testing. `apply` needs Linux (`/proc`), as do
the installer and units. Windows is not supported.

**Why is a new host in observe mode?**
So that joining cannot delete anything. A host starts deleting only when `fleet.yaml` lists it with `mode: auto`.

**Can the pool server delete things on my hosts?**
It can change the config a host fetches, but a host applies only the narrowing of its own local allow-list. A server
that asks for a new `clean: true` path is ignored and flagged. See [concepts](concepts.md#config-trust).

**The page says "clean root X not in the sandbox".**
The fleet file added a `clean: true` path that the apply unit's `ReadWritePaths` does not have. Run the install
command on that host again so it recomputes them.

**A scan says it is partial.**
Some directory was unreadable (the scan user lacks `CAP_DAC_READ_SEARCH` on it) or a collector failed. Sizes then
are a lower bound and the item is never proposed.

**Why does `silo memo` skip my step wrongly?**
The key covers the step's name, command, tracked files you selected, `--key-env` values and `--key-image`
digests. Anything else the step reads is invisible to it. Widen the key, or do not memo that step. See
[memo.md](memo.md#what-must-be-in-the-key).

**How do I stop all cleanup right now?**
Put `mode: paused` under `defaults` in `fleet.yaml`, or on one host `sudo systemctl disable --now
silo-apply.timer`.

**How do I remove Silo?**
`sudo deploy/uninstall.sh` (add `--purge` to remove the data too). See [deployment](deployment.md#uninstall).

**Why a new tool and not one of the existing ones?**
See [Related projects](../README.md#related-projects): each of them does a part of this well, and for a single
host or a single kind of cache you may be better served by them.
