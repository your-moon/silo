# Security policy

## Reporting a vulnerability

Please report security problems privately, using GitHub's private vulnerability reporting: open the **Security**
tab of this repository and choose **Report a vulnerability**. Do not open a public issue for a vulnerability.

Include what you found, the version (`silo version`), and the smallest steps that show it. You can expect an answer
within a week. We will tell you when a fix is released and credit you if you want.

## Supported versions

Silo is young. Only the latest release receives fixes.

## Scope

Silo deletes files as a privileged service and runs an HTTP server that holds tokens. Reports that matter most:

- deleting something outside the directories a host's own `silo.yaml` marks `clean: true`, or something a
  running container uses, or a way to widen that allow-list from the pool server,
- a way around the systemd sandbox of the apply unit,
- reading or writing another project's `silo memo` records or build cache entries, or another host's config or
  snapshots, or enrolling a host without the enroll token,
- a token leaking into a log, a page or a process list.

How the pieces trust each other, and what an operator must do (private network, TLS in front of the server), is in
[docs/security.md](docs/security.md). The pool server speaks plain HTTP by design; running it on an untrusted
network without a TLS proxy is a deployment problem, not a vulnerability.
