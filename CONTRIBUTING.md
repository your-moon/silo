# Contributing

Thanks for looking at Silo. Bug reports, questions and pull requests are welcome. By taking part you agree to the
[Code of Conduct](CODE_OF_CONDUCT.md). Report vulnerabilities as described in [SECURITY.md](SECURITY.md), not in a
public issue.

## Before you open an issue

- A bug: use the bug report template. Say what you ran, what you expected and what happened, with `silo version`
  and your OS. For a wrong cleanup decision, the output of `silo plan` and the relevant part of your config help
  most. Remove host names and paths you do not want to share.
- A feature: use the feature request template and describe the problem first. Silo deliberately deletes little, so
  ideas that widen what it may delete need a clear argument.

## Development

Needs Go 1.25 or newer. No other tools are required unless you change the web app.

```sh
go build ./...
go vet ./...
go test ./...
gofmt -l .          # prints nothing when the code is formatted
```

`go test ./...` is expected to pass on Linux and macOS. The tests that need Docker run only with
`SILO_DOCKER_TESTS=1`.

### The web app

The pool server's pages are a SolidJS app in `web/`. It needs [Bun](https://bun.sh). Its build is committed in
`internal/webui/dist`, and CI fails when that does not match the sources.

```sh
cd web
bun install
SILO_URL=http://127.0.0.1:4180 bun run dev   # live reload against a running `silo serve`
bun run test
bun run build                                # writes internal/webui/dist: commit it
```

`internal/report/ui/style.css` is shared by the app and `silo report`. The sidebar, tables and figures are in it; what
only the app has is in `web/src/app.css`.

### Things the tests check for you

- Every key in the config structs must be named in [docs/configuration.md](docs/configuration.md) and every flag in
  `cmd/silo` must appear in [docs/cli.md](docs/cli.md). Add the row when you add the key or flag.
- `docs/samples/*.html` are rendered from synthetic fixtures. After a change to the report run
  `go test ./internal/report -run TestWriteSamples -update` and commit the result.
- Fixtures under `testdata/` are synthetic (see `testdata/README.md`). Do not add output captured from a real host:
  it carries host names, image names and project paths.

## Pull requests

- Keep a pull request to one change. Say what changed and why, and how you tested it.
- Add or update tests. Code that decides what to delete needs a test that fails when the rule is broken.
- Add a line to `CHANGELOG.md` under Unreleased for anything a user would notice.
- Do not include real host names, addresses, project names or tokens in code, tests, docs or examples. Use
  `ci-1`, `ci-2`, `192.0.2.x`, `gitlab.example.com`, `registry.example.com` and `acme/...`.

Commit messages: a short imperative subject (`Fix the headroom of a half-full disk`), then a body that says why.

## Design rules worth knowing

- Measuring, planning and deleting are separate. `scan`, `plan`, `report` and `alerts` never delete.
- The pages and `silo apply` share one policy (`internal/apply`); do not teach a page something apply would refuse.
- The host's own `silo.yaml` is the allow-list of what may be deleted. Central config may only narrow it.
- A CI helper (`silo memo`, the build cache) must fail open: when it cannot answer, the job runs as it would without it.

See [docs/architecture.md](docs/architecture.md) for the packages.
