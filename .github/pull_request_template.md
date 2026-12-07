## What and why

## How it was tested

<!-- commands you ran; for cleanup rules, the test that fails when the rule is broken -->

## Checklist

- [ ] `go build ./... && go vet ./... && go test ./...` pass and `gofmt -l .` prints nothing
- [ ] New config keys are in `docs/configuration.md`, new flags in `docs/cli.md`
- [ ] If the pages changed: `go test ./internal/report -run TestWriteSamples -update` was run
- [ ] `CHANGELOG.md` has a line under Unreleased if a user would notice the change
- [ ] No real host names, addresses, project names or tokens in code, tests, docs or examples
