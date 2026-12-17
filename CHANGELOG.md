# Changelog

All notable changes to this project are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed

- `silo apply` recorded a run as `evicted` when it deleted everything it was allowed to and the disk was still
  below its reserve. Such a run is now `below` (the warning state on the host page), with the shortfall per disk
  in the detail and the log, so a cache nobody listed as `clean: true` is seen before the disk fills.
- A glob cache entry no longer turns a plain file or a symlink next to the cache directories into an item. Apply
  can only empty a plain directory, so such a match (cargo's `.crates.toml` beside `registry/`) failed every run.

## [0.1.0] - Unreleased (the release day is set when the tag is pushed)

First public release. Silo has run on a small fleet of self-hosted GitLab runner hosts before this release.

### Added

- `silo scan`, `plan`, `report`, `alerts`: measure disks, directory caches, Docker images, volumes and BuildKit
  cache; plan cleanup by idle time per cost to refill with a per-disk headroom; one-page HTML reports; alerts for
  disk fill, forecasts, budgets and stale scans.
- `silo apply`: cleanup of `clean: true` caches (whole, by child, by file, by git checkout, by Gradle home unit) and
  regenerable Docker data, with observe and paused modes, a size cap per run and a systemd sandbox.
- `silo serve`, `join`, `push`, `hosts`, `config show`: the pool server with a fleet page, per-host pages,
  per-host config merged from `fleet.yaml`, host tokens, enrollment, alert webhooks and runner pool comparisons of
  job times.
- `silo memo`: skip a CI step whose exact inputs already passed, with records verified against GitLab job tokens.
- `silo db`: warm throwaway Postgres databases from a template per hash of the migrations.
- Remote build cache store with a Gradle HTTP adapter; `silo gradle init` and `seed-ro`.
- `deploy/`: `install.sh`, `uninstall.sh`, `rollout.sh` and systemd units.
- Configuration keys `registry_hosts` and `gitlab_url`, so no registry or GitLab address is built in.
- Documentation under `docs/`, with sample pages rendered from synthetic fixtures, and tests that fail when a
  config key or a command flag is not documented.

[Unreleased]: https://github.com/your-moon/silo/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/your-moon/silo/releases/tag/v0.1.0
