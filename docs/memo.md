# silo memo: skipping steps that already passed

`silo memo` is a generic building block. Put it in front of any CI command, in any language, and the command is
skipped when the same project already ran it to success on exactly the same inputs.

```yaml
script:
  - silo memo --key-files 'go.mod' --key-files 'go.sum' --key-files '**/*.go' -- go vet ./...
  - silo memo --name web-lint --key-files 'web/**' --key-image node:22 -- npm --prefix web run lint
  - silo memo --key-env GOFLAGS -- make test
  - silo memo --key-files 'web/**' --out web/dist -- npm --prefix web run build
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
- the local digest of each `--key-image` (read from the Docker API on the socket),
- the `--out` paths, if there are any (their order does not matter; a step without `--out` has the key it always had).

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

## Outputs

A step that makes something later steps need can only be skipped when that something comes back too. Name it with
`--out PATH` (a file or a directory, repeatable, relative to the repository top like `--key-files`, no globs):

- **On a pass** the paths are packed into a tar.gz and uploaded, and only when the server has it is the pass
  recorded. A path that the command did not make, outputs over `--max-out-size` or a failed upload mean a line on
  stderr and no record. The exit code is still the command's 0. A failed command stores nothing.
- **On a hit** the archive is downloaded (60 seconds at most), compared with the sha256 in the record and put in place
  of what is there: a file that is not part of the stored build is gone afterwards. The line then ends with
  `restored <size>); skipped`, the size being that of the archive.
- **If anything is wrong with it** (missing, truncated, other sha256, refused by a check below) a warning says so, the
  paths are left as they were, and the command runs. Its pass stores the outputs again.

What to know before using it:

- Give an output that is not in git a line in `.gitignore`, or leave it out with `--key-files`. An untracked file that
  is not ignored is part of the key, so the next run in the same work tree would not hit.
- What is packed is what is there after the command, also files an earlier build left. Let the command empty its
  output directory, or let the runner clean the work tree (GitLab does by default).
- Kept: contents, permissions (`rwx` bits), empty directories and symlinks. Not kept: owners and times (a restored
  file is as new as the restore). Sockets, pipes and devices are refused.
- Every job of the project can read the outputs. Do not name a path that holds a secret.
- A directory that is a mount point cannot be replaced, so such a step runs every time.

Checks, both when packing and before anything is put in place:

- A path is relative, has no `..`, is not the repository top and has no `.git` anywhere in it; its parent directories
  are real directories, not symlinks.
- Every archive entry is a file, a directory or a symlink inside a declared path, and never lies behind a symlink.
  A symlink that leads out of the repository, also by way of other symlinks, or into `.git` is refused.
- `--max-out-size` holds for the archive and for what it unpacks to.
- Unpacking happens in a private `.silo-memo-*` directory at the repository top (it ignores itself in git and is
  removed at the end). The outputs are renamed into place only once the whole archive has passed, and a failure puts
  the old ones back.

### Branches

A job on the default branch or a tag stores its outputs in the project's namespace. A job on any other branch and a
merge request pipeline store theirs in a second one, which all branches of the project share. They look there first
and then in the project's; a default branch job never looks in theirs. So a branch can use what the default branch
built, and nothing a branch built ends up in a default branch build.

This is only as good as what GitLab says about the job. When GitLab does not tell the server the default branch
(it reads `default_branch` from the job or from `GET /projects/:id` with the job token), only merge request pipelines
are kept apart, and a job on another branch counts as the default branch. The build cache follows the same rule.
Steps without `--out` have no outputs to poison and keep one namespace for all branches.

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

`GET /api/v1/memo/<key>/artifact` and `PUT /api/v1/memo/<key>/artifact` carry the outputs of a step with `--out`. Both
wait for GitLab to verify the token. `Silo-Artifact-Sha256` is what a PUT must hash to (400 otherwise) and which
archive a GET wants. An archive over 512 MiB is refused (413), and a record whose archive is not there is refused (409).
The client gives an upload 2 minutes.

A lookup does not wait for GitLab; a write does. A lookup carries `Silo-Project-Id: $CI_PROJECT_ID`. When the token
is not verified yet, the server answers at once from that project's records and verifies the token in the
background (at most 64 at a time), so the record POST that follows finds it cached. This is safe because the key is
a sha256 of the step's inputs: it cannot be guessed without them, so a job that claims a project that is not its
own can only read keys it could compute from that project's own inputs, and never write one. Nothing is counted
for the page until GitLab says the token belongs to the claimed project; a false claim leaves one log line
(`memo_project_claim_mismatch`, no token) and nothing else. One lookup does wait: that of a key only a branch has
outputs for, because the server must first know which branch the job is on.

Records are `DATA/memo/<project-hash>/<key>.json` (name, project, host, job id, duration, time; never a token,
never an env value), kept 14 days, at most 50,000 per project (the oldest go), pruned on write. Outputs are
`DATA/memo/<project-hash>/artifacts/<key>.tar.gz` and go with their record; an archive whose record never came goes
after an hour. There is no cap on their total size: before using `--out` widely, compare 14 days of distinct builds
with the disk that holds DATA. The "Job times" page has a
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
