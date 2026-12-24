# silo memo: skipping steps that already passed

`silo memo` is a generic building block. Put it in front of any CI command, in any language, and the command is
skipped when the same project already ran it to success on exactly the same inputs.

```yaml
script:
  - silo memo --key-files 'go.mod' --key-files 'go.sum' --key-files '**/*.go' -- go vet ./...
  - silo memo --name web-lint --key-files 'web/**' --key-image node:22 -- npm --prefix web run lint
  - silo memo --key-env GOFLAGS -- make test
```

On a hit it prints `silo memo: <name> passed for these exact inputs on <host> at <time> (job <id>, <duration>);
skipped` and exits 0. On anything else it runs the command (same stdin, stdout, stderr and exit code, SIGINT and
SIGTERM forwarded) and, only when the exit code is 0, records the pass. A failure is never recorded.

This is the same idea as the "skip if the tested tree is unchanged" checks some projects build around git tree
hashes, packaged as one command with the record kept on your own pool server. See the
[README](../README.md#related-projects) for when to use something else.

## How the key works

The key is the sha256 of:

- the step's name (`--name`, default `$CI_JOB_NAME`),
- the command and its arguments,
- `$CI_PROJECT_PATH`,
- the `--key-files` globs as written, and the tracked files they select,
- the values of the `--key-env` variables (an unset variable differs from an empty one),
- the local digest of each `--key-image` (read from the Docker API on the socket).

Details:

- Files cost no reads: a clean tracked file is its git object id from `git ls-files -s`. A tracked file the work
  tree changed (`git ls-files -m`), a deleted one, and an untracked file that is not gitignored and matches a glob
  are hashed by content, so a dirty tree never borrows the key of a clean one. A staged change counts.
- No `--key-files` means the whole tree, so the step only hits on an identical tree. Globs: `**` is any number of
  directories, other segments are `path.Match` patterns, a name like `src` selects everything below it; they are
  relative to the repository top.
- Gitignored files are not in the key. Name what a step reads from there with `--key-env`, or do not memo that step.
- If the key cannot be built (not a git repository, an image digest that cannot be read, no Docker socket), the
  step simply runs and a line on stderr says why. The memo never guesses.
- Speed: the `git ls-files` calls and every `--key-image` lookup run at the same time. The lookup is one request
  with no proxy, no redirects and a 1 second dial timeout.

## What must be in the key

Anything the step reads that is not a tracked file: environment variables (`--key-env`), base images
(`--key-image`), generated or downloaded files that are not gitignored (they are hashed, so a changing download
makes the step run every time, which is correct but useless: leave such steps out).

Do not memo a step that calls the network (it can fail or answer differently tomorrow) or one that deploys or
publishes (a skipped deploy is a deploy that did not happen). The memo does not know what a command reads: a step
whose result depends on something outside the key will be skipped wrongly. The key says "these inputs", never
"this result is still true".

## Forcing a run

`SILO_MEMO=off` runs the command and neither looks up nor records. `SILO_MEMO=refresh` runs it and records again
even on a hit. Set it as a CI variable on the pipeline or in the job.

## Server side

`GET /api/v1/memo/<key>` and `POST /api/v1/memo/<key>`, both with `JOB-TOKEN: $CI_JOB_TOKEN`. The server asks
GitLab who the token is (`GET <gitlab_url>/api/v4/job`) and takes the project id from the job's pipeline. The token
is only ever sent to the `gitlab_url` of `fleet.yaml`. A verified token is cached for an hour, and concurrent
requests for one token share one GitLab call. A project reads and writes only its own records (they are stored
under that verified id); a POST whose body names another project is refused (403). If `gitlab_url` is not set,
GitLab is down or the token is not accepted, a write is refused. No other credential exists. The client gives a
lookup 2 seconds and a record 5 seconds and falls back to running the command.

A read does not wait for GitLab; a write does. A lookup carries `Silo-Project-Id: $CI_PROJECT_ID`. When the token
is not verified yet, the server answers at once from that project's records and verifies the token in the
background (at most 64 at a time), so the record POST that follows finds it cached. This is safe because the key is
a sha256 of the step's inputs: it cannot be guessed without them, so a job that claims a project that is not its
own can only read keys it could compute from that project's own inputs, and never write one. Nothing is counted
for the page until GitLab says the token belongs to the claimed project; a false claim leaves one log line
(`memo_project_claim_mismatch`, no token) and nothing else.

Records are `DATA/memo/<project-hash>/<key>.json` (name, project, host, job id, duration, time; never a token,
never an env value), kept 14 days, at most 50,000 per project (the oldest go), pruned on write. The "Job times" page has a
"Skipped steps" section per project: hits, misses, minutes saved and the last hit.

## Adopting it

1. Once, in `fleet.yaml` on the pool server: `gitlab_url: https://gitlab.example.com` (the server reloads the
   file). Until then every lookup misses.
2. Make the binary reachable in jobs. Shell runners: the host path `/usr/local/bin/silo` (installed by
   `deploy/install.sh` and `deploy/rollout.sh`), and set `SILO_URL=http://192.0.2.10:4180` as a CI/CD variable of
   the group. Docker-executor runners: download it in the job, checking the hash the server sends:

   ```sh
   curl -fsS -D /tmp/silo.hdr "$SILO_URL/download/silo" -o /tmp/silo \
     && [ "$(sha256sum /tmp/silo | cut -d' ' -f1)" = "$(tr -d '\r' < /tmp/silo.hdr | awk 'tolower($1)=="x-silo-sha256:" {print $2}')" ] \
     && chmod +x /tmp/silo
   ```

   The job needs `git` (the key reads the repository) and, for `--key-image`, the Docker socket.
3. Prefix a step with `silo memo ... --`. Check the "Skipped steps" section after a few pipelines.
