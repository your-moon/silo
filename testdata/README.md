# Test fixtures

Everything here is generated, not captured. `testdata/gen/main.go` writes every file from a seeded PRNG, with invented
values only: generic images (postgres, redis, nginx and a fictional `registry.example.com/acme/` project), made-up paths
under `/srv/ci/`, runner `r-ci-1`, and ids picked by the PRNG. No file comes from a real host.

The shapes follow the real Docker Engine API and a real Linux host, so the parsers are tested against the formats they
meet in practice. Each file holds a few dozen entries.

| file | what it stands for |
| --- | --- |
| `apidf.ci-1.json` | `GET /system/df` of the Docker Engine API (images, volumes, build cache) |
| `apips.ci-1.json` | `GET /containers/json?all=1` (containers, their mounts and labels) |
| `buildx.ci-1.txt` | `docker buildx du --verbose` text output (the CLI fallback path) |
| `mountinfo.ci-1.txt` | `/proc/self/mountinfo` |
| `sysdf.ci-1.json` | `docker system df -v --format json` (the CLI fallback path) |

Tests in `internal/scan` read them and assert behaviour (what is in use, dangling, approximate, owned by which project),
not the totals of any real machine.

## Regenerate

```sh
go run ./testdata/gen
```

The output is deterministic: running it twice leaves `git status` clean. To add a case, add an entity to the generator
(the entities the tests look up by name are the `pinned*` constants), regenerate, and commit the generator and the
files together. Never paste output from a real machine into this directory: it carries host names, image names, project
paths and ids.
