#!/usr/bin/env bash
# Roll a new silo build out to hosts that already run it, from the operator's machine.
#
#   deploy/rollout.sh [--dry-run] HOST...        the first host is the canary
#
# Builds linux/amd64 with `git describe` stamped in, then for each host in the order given: copy the binary,
# run it there once (`silo version` must match), install it (the old one is kept as silo.prev), restart
# silo-serve if that host runs it, run one scan, and check /healthz shows the host fresh. It stops at the
# first host that fails and prints the command that undoes that host. Later hosts are not touched.
#
# sudo: the password is typed here, once per host, and goes to `sudo -S` on the host's stdin. It is never an
# argument and never written to a file. A host where `sudo -n` already works is not asked.
# SSH_JUMP=user@jump          reach the hosts through this jump host (ssh ProxyJump)
# SSH_JUMP_HOSTS="a b"        only these hosts use it (default: all of them)
# Hosts are whatever ssh accepts (name, user@name, an alias from ~/.ssh/config).
set -euo pipefail

die() { echo "rollout.sh: $*" >&2; exit 1; }

DRY=no
case "${1:-}" in
  --dry-run) DRY=yes; shift ;;
  -h|--help) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 0 ;;
esac
[ $# -ge 1 ] || die "usage: rollout.sh [--dry-run] HOST... (the first is the canary)"
HOSTS=("$@")

ROOT=$(cd "$(dirname "$0")/.." && pwd)
VERSION=$(cd "$ROOT" && git describe --always --dirty --tags 2>/dev/null || echo dev)
SSH_BASE=(-o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15)

opts_for() { # ssh options for one host (the jump host, if it applies)
  local h=$1 j
  OPTS=("${SSH_BASE[@]}")
  if [ -n "${SSH_JUMP:-}" ]; then
    if [ -z "${SSH_JUMP_HOSTS:-}" ]; then OPTS+=(-o "ProxyJump=$SSH_JUMP")
    else
      for j in $SSH_JUMP_HOSTS; do
        if [ "$j" = "$h" ]; then OPTS+=(-o "ProxyJump=$SSH_JUMP"); fi
      done
    fi
  fi
}

undo_for() {
  local h=$1
  opts_for "$h"
  if ! grep -qx installed "$TMPDIR_ROLL/out" 2>/dev/null; then echo "nothing was installed on $h: nothing to undo"; return; fi
  echo "undo $h:"
  echo "  ssh ${OPTS[*]} $h 'sudo mv -f /usr/local/bin/silo.prev /usr/local/bin/silo && (sudo systemctl restart silo-serve.service 2>/dev/null || true)'"
}

# The script that runs as root on the host. The version is the only thing substituted.
remote_script() {
  cat <<EOF
set -eu
NEW=/tmp/silo.rollout.$$
chmod 0755 "\$NEW"
GOT=\$("\$NEW" version) || { echo "the new binary does not run on this host"; exit 1; }
[ "\$GOT" = "$VERSION" ] || { echo "binary reports \$GOT, expected $VERSION"; exit 1; }
if [ -e /usr/local/bin/silo ]; then cp -p /usr/local/bin/silo /usr/local/bin/silo.prev; fi
install -m 0755 "\$NEW" /usr/local/bin/silo.new
mv -f /usr/local/bin/silo.new /usr/local/bin/silo
echo installed
rm -f "\$NEW"
if systemctl cat silo-serve.service >/dev/null 2>&1; then
  systemctl restart silo-serve.service </dev/null
  echo "restarted silo-serve"
fi
if systemctl is-active --quiet silo-db.service 2>/dev/null; then
  systemctl restart silo-db.service </dev/null
  echo "restarted silo-db"
fi
systemctl start silo-scan.service </dev/null
echo "scan done"
EOF
}

# What the operator can check without sudo: the version on disk and /healthz seeing a fresh scan from this host.
remote_check() {
  cat <<'EOF'
H=$(hostname)
VER=$(/usr/local/bin/silo version)
URL=$(sed -n 's/^SILO_SCAN_ARGS=.*--\(server\|push\) \([^ ]*\).*/\2/p' /etc/silo/scan.env | head -n 1)
[ -n "$URL" ] || { echo "no server URL in /etc/silo/scan.env"; exit 1; }
AGE=$(curl -fsS --max-time 10 "$URL/healthz" | sed -n "s/.*\"$H\":\([0-9]*\).*/\1/p")
[ -n "$AGE" ] || { echo "$URL/healthz does not list $H"; exit 1; }
echo "version=$VER age=$AGE"
[ "$AGE" -lt 180 ] || { echo "last scan of $H is ${AGE}s old"; exit 1; }
EOF
}

deploy_host() {
  local h=$1 tmpdir=$2
  opts_for "$h"
  echo "== $h"
  scp -q "${OPTS[@]}" "$tmpdir/silo" "$h:/tmp/silo.rollout.$$" || { echo "copy failed"; return 1; }
  local rc=0
  install_and_check "$h" || rc=1
  # shellcheck disable=SC2029  # the pid is meant to expand here, it names the file scp wrote
  ssh -n "${OPTS[@]}" "$h" "rm -f /tmp/silo.rollout.$$" >/dev/null 2>&1 || true   # left over only when the sudo step failed
  return $rc
}

install_and_check() {
  local h=$1 pw=""
  opts_for "$h"
  # -n: an ssh that needs no input must not read ours, or it swallows a password piped to this script.
  if ssh -n "${OPTS[@]}" "$h" 'sudo -n true' >/dev/null 2>&1; then
    remote_script | ssh "${OPTS[@]}" "$h" 'sudo -n sh -s' 2>&1 | tee -a "$TMPDIR_ROLL/out" || return 1
  else
    read -rsp "sudo password on $h: " pw; echo >&2
    # printf is a shell builtin: the password is on a pipe, not in any argument list
    { printf '%s\n' "$pw"; remote_script; } | ssh "${OPTS[@]}" "$h" "sudo -S -p '' sh -s" 2>&1 | tee -a "$TMPDIR_ROLL/out" || { pw=""; return 1; }
    pw=""
  fi
  ssh "${OPTS[@]}" "$h" 'sh -s' < <(remote_check) || return 1
}

if [ "$DRY" = yes ]; then
  echo "version $VERSION; would build linux/amd64 and roll out in this order (first = canary): ${HOSTS[*]}"
  for h in "${HOSTS[@]}"; do opts_for "$h"; echo "  $h: scp, sudo install (keeps silo.prev), restart serve if present, one scan, /healthz check; ssh opts: ${OPTS[*]}"; done
  exit 0
fi

TMPDIR_ROLL=$(mktemp -d)
trap 'rm -rf "$TMPDIR_ROLL"' EXIT
: > "$TMPDIR_ROLL/out"
echo "building silo $VERSION (linux/amd64)"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X github.com/your-moon/silo/internal/version.Version=$VERSION" -o "$TMPDIR_ROLL/silo" ./cmd/silo)

for h in "${HOSTS[@]}"; do
  : > "$TMPDIR_ROLL/out"
  if deploy_host "$h" "$TMPDIR_ROLL"; then
    echo "ok $h"
    undo_for "$h"
  else
    echo "FAILED on $h; the hosts after it were not touched." >&2
    undo_for "$h" >&2
    exit 1
  fi
done
echo "rolled out silo $VERSION to: ${HOSTS[*]}"
