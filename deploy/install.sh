#!/bin/sh
# Install silo on this host. POSIX sh: it runs as `curl ... | sudo sh -s -- ARGS` on any distro.
#
# Join a new host (the pool server hands out the installer, its own binary and the units):
#   curl -fsS http://SERVER:4180/install.sh | SILO_ENROLL_TOKEN=ENROLL_TOKEN sudo --preserve-env=SILO_ENROLL_TOKEN sh -s -- agent [--force]
#   (the enroll token goes in the environment, not in the arguments: arguments show in ps and shell history.
#    --join TOKEN still works for now but is deprecated; --join - reads the token from stdin when the script
#    is run from a file, not through a pipe. --force rotates the token of a host that joined; a REVOKED host
#    cannot join again until the operator runs `silo hosts delete NAME` on the server.)
# Re-run on a joined host (new binary, units, sandbox roots from the fetched config):
#   curl -fsS http://SERVER:4180/install.sh | sudo sh -s -- agent
# The pool server itself:
#   sudo deploy/install.sh server --listen ADDR:PORT [--listen ADDR:PORT]... [--legacy-token]
# (a fresh server has no shared legacy token: --legacy-token turns it on; an existing install keeps its setting)
# From a checkout with a built binary (legacy, shared token):
#   sudo deploy/install.sh agent --server URL --token-from FILE [--config FILE]
#
# The host's config lives on the server (/etc/silo/fleet.yaml there); /etc/silo/silo.yaml is only
# the fallback when the server and the last good copy are both unavailable. The cleanup (silo-apply.timer)
# empties the directories marked `clean: true` in the effective config and, with `docker: true` (the default) in
# mode auto, evicts Docker data through the Docker API (runner cache volumes, owned images). Its unit may write
# only the clean: roots on the file system; run this again after the config changes a clean: path. The unit runs
# with the docker group, which is root-equivalent: see docs/security.md. uninstall.sh reverses it. Safe to run again.
set -eu

DEFAULT_SERVER="@@SILO_SERVER@@"   # the pool server replaces this when it serves the script

die() { echo "install.sh: $*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "run as root (sudo)"

ROLE=agent
case "${1:-}" in
  server|agent) ROLE=$1; shift ;;
  -*|"") ;;
  *) die "usage: install.sh [server|agent] [options]" ;;
esac

CONFIG="" SERVER="" TOKEN_FROM="" LISTENS="" JOIN_TOKEN="" FORCE="" NO_LEGACY="" LEGACY_OPT=""
while [ $# -gt 0 ]; do
  case "$1" in
    --config) [ $# -ge 2 ] || die "$1 needs a value"; CONFIG=$2; shift 2 ;;
    --server) [ $# -ge 2 ] || die "$1 needs a value"; SERVER=$2; shift 2 ;;
    --token-from) [ $# -ge 2 ] || die "$1 needs a value"; TOKEN_FROM=$2; shift 2 ;;
    --join)
      [ $# -ge 2 ] || die "$1 needs the enroll token"
      if [ "$2" = - ]; then IFS= read -r JOIN_TOKEN || true
      else
        JOIN_TOKEN=$2
        echo "install.sh: warning: --join TOKEN is deprecated, the token shows in ps and shell history; set SILO_ENROLL_TOKEN instead" >&2
      fi
      shift 2 ;;
    --force) FORCE=--force; shift ;;
    --listen) [ $# -ge 2 ] || die "$1 needs a value"; LISTENS="$LISTENS $2"; shift 2 ;;
    --no-legacy-token) NO_LEGACY=--no-legacy-token; shift ;;
    --legacy-token) LEGACY_OPT=yes; shift ;;
    *) die "unknown option $1" ;;
  esac
done

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT INT TERM

# Where the files come from: a checkout (the script sits next to the units) or the pool server.
HERE=""
LOCAL=no
if [ -f "$0" ] && [ -f "$(dirname "$0")/silo-scan.service" ]; then HERE=$(cd "$(dirname "$0")" && pwd); LOCAL=yes; fi

if [ -z "$SERVER" ]; then
  case "$DEFAULT_SERVER" in @@*) ;; *) SERVER=$DEFAULT_SERVER ;; esac
fi
SERVER=${SERVER%/}

sha256_of() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

# 1. The binary: SILO_BIN, one next to the script, or the server's own (sha256 verified).
BIN=${SILO_BIN:-}
if [ -z "$BIN" ] && [ "$LOCAL" = yes ]; then
  for c in "$(dirname "$HERE")/silo" "$HERE/silo"; do [ -x "$c" ] && BIN=$c && break; done
fi
if [ -z "$BIN" ]; then
  [ -n "$SERVER" ] || die "no silo binary here and no --server to download it from (build it, or set SILO_BIN)"
  [ "$(uname -s)-$(uname -m)" = Linux-x86_64 ] || die "the server hands out a linux/amd64 binary; this host is $(uname -sm)"
  command -v curl >/dev/null 2>&1 || die "curl is required"
  curl -fsS --max-time 180 -D "$TMP/hdr" -o "$TMP/silo" "$SERVER/download/silo" || die "cannot download $SERVER/download/silo"
  WANT=$(tr -d '\r' < "$TMP/hdr" | awk 'tolower($1)=="x-silo-sha256:" {print $2}' | tail -n 1)
  [ -n "$WANT" ] || die "the server sent no X-Silo-Sha256 header"
  [ "$(sha256_of "$TMP/silo")" = "$WANT" ] || die "downloaded binary does not match its sha256 ($WANT)"
  chmod 0755 "$TMP/silo"
  BIN=$TMP/silo
fi
[ -x "$BIN" ] || die "$BIN is not executable"
VERSION=$("$BIN" version) || die "$BIN does not run on this host"
echo "silo $VERSION"

# Units: from the checkout, or from the server. Fetched now so a failed download leaves the host as it was.
UNITS="silo-scan.service silo-scan.timer silo-pulse.service silo-pulse.timer silo-apply.service silo-apply.timer"
if [ "$ROLE" = server ]; then UNITS="$UNITS silo-serve.service"; fi
for u in $UNITS; do
  if [ "$LOCAL" = yes ]; then cp "$HERE/$u" "$TMP/$u"
  else curl -fsS --max-time 30 -o "$TMP/$u" "$SERVER/deploy/$u" || die "cannot download unit $u"; fi
done

# 2. Join first, so a wrong enroll token changes nothing on this host.
install -d -m 0755 /etc/silo
if [ "$ROLE" = agent ]; then
  [ -n "$SERVER" ] || die "agent needs --server URL"
  if [ -z "$JOIN_TOKEN" ] && [ -n "${SILO_ENROLL_TOKEN:-}" ]; then JOIN_TOKEN=$SILO_ENROLL_TOKEN; fi
  if [ -n "$JOIN_TOKEN" ]; then
    SILO_ENROLL_TOKEN=$JOIN_TOKEN "$BIN" join --server "$SERVER" --token-file "$TMP/token" $FORCE || die "join failed (a name that already joined needs --force)"
  elif [ -n "$TOKEN_FROM" ]; then
    (umask 077; tr -d '[:space:]' < "$TOKEN_FROM" > "$TMP/token")
    LEGACY=yes
  elif [ -s /etc/silo/token ]; then
    cp /etc/silo/token "$TMP/token"
  else
    die "this host has no token: run the join command from the pool (set SILO_ENROLL_TOKEN and run install.sh agent, see the top of this script)"
  fi
fi

# 3. Files.
CREATED=no
if ! id silo >/dev/null 2>&1; then
  useradd --system --no-create-home --home-dir /var/lib/silo --shell /usr/sbin/nologin silo
  CREATED=yes
fi
MANIFEST=/var/lib/silo/.install-manifest   # outlives /etc/silo so a later --purge knows who made the user
install -d -o silo -g silo -m 0750 /var/lib/silo /var/lib/silo/local
if [ "$ROLE" = server ]; then install -d -o silo -g silo -m 0750 /var/lib/silo/pool; fi
if [ "$CREATED" = yes ]; then echo "user_created=yes" >> "$MANIFEST"; fi

install -d -m 0755 /usr/local/bin
install -m 0755 "$BIN" /usr/local/bin/silo.new
mv -f /usr/local/bin/silo.new /usr/local/bin/silo

# The local config is only the fallback: never overwritten once it exists.
if [ -z "$CONFIG" ]; then
  CONFIG=$TMP/fallback.yaml
  {
    echo "# Fallback only: used when the pool server and the last good copy are both unavailable."
    echo "# The real config is this host's entry in fleet.yaml on the server. observe = never deletes."
    echo "mode: observe"
  } > "$CONFIG"
fi
[ -r "$CONFIG" ] || die "cannot read $CONFIG"
if [ -e /etc/silo/silo.yaml ]; then
  cmp -s "$CONFIG" /etc/silo/silo.yaml || { install -m 0644 "$CONFIG" /etc/silo/silo.yaml.new; echo "kept your /etc/silo/silo.yaml; the shipped one is /etc/silo/silo.yaml.new"; }
else
  install -m 0644 "$CONFIG" /etc/silo/silo.yaml
fi

for u in $UNITS; do install -m 0644 "$TMP/$u" "/etc/systemd/system/$u"; done
install -d -m 0755 /etc/systemd/system/silo-apply.service.d

TOKEN_ARGS="--token-file /etc/silo/token"
if [ "$ROLE" = server ]; then
  # No --listen on a host that already runs the server (a migrated one too): its serve.env args are kept.
  REUSE=""
  if [ -z "$LISTENS" ] && [ -r /etc/silo/serve.env ]; then REUSE=$(sed -n 's/^SILO_SERVE_ARGS=//p' /etc/silo/serve.env); fi
  [ -n "$LISTENS" ] || [ -n "$REUSE" ] || die "server needs at least one --listen ADDR:PORT"
  case " $REUSE " in *" --no-legacy-token "*) NO_LEGACY=--no-legacy-token ;; esac
  # The shared legacy token is off on a fresh install. It stays on where the install already has it
  # (a legacy-token file, or --token-file in serve.env) or when --legacy-token asks for it.
  if [ -z "$NO_LEGACY" ] && [ -z "$LEGACY_OPT" ] && [ ! -e /etc/silo/legacy-token ]; then
    case " $REUSE " in *" --token-file "*) ;; *) NO_LEGACY=--no-legacy-token ;; esac
  fi
  # The legacy shared token (hosts that have not joined yet) moves aside; the host's own token takes /etc/silo/token.
  if [ -z "$NO_LEGACY" ] && [ ! -e /etc/silo/legacy-token ]; then
    if [ -s /etc/silo/token ]; then cp -p /etc/silo/token /etc/silo/legacy-token
    else (umask 077; head -c 32 /dev/urandom | base64 | tr -d '\n=' > /etc/silo/legacy-token); fi
  fi
  if [ ! -e /etc/silo/enroll-token ]; then (umask 077; head -c 32 /dev/urandom | base64 | tr -d '\n=/+' > /etc/silo/enroll-token); fi
  chown root:silo /etc/silo/enroll-token; chmod 0640 /etc/silo/enroll-token
  [ -e /etc/silo/legacy-token ] && { chown root:silo /etc/silo/legacy-token; chmod 0640 /etc/silo/legacy-token; }
  if [ -n "$REUSE" ]; then
    FIRST="" PREV=""
    for w in $REUSE; do
      if [ "$PREV" = --listen ]; then FIRST=$w; break; fi
      PREV=$w
    done
    [ -n "$FIRST" ] || die "no --listen in /etc/silo/serve.env: pass --listen ADDR:PORT"
    ARGS=$REUSE
  else
    FIRST=${LISTENS# }; FIRST=${FIRST%% *}
    ARGS=""
    for l in $LISTENS; do ARGS="$ARGS --listen $l"; done
    ARGS="$ARGS --enroll-token-file /etc/silo/enroll-token --fleet /etc/silo/fleet.yaml"
    if [ -n "$NO_LEGACY" ]; then ARGS="$ARGS --no-legacy-token"; else ARGS="$ARGS --token-file /etc/silo/legacy-token"; fi
  fi
  PORT=${FIRST##*:}
  SERVER=http://127.0.0.1:$PORT
  echo "SILO_SERVE_ARGS=${ARGS# }" > /etc/silo/serve.env
  systemctl daemon-reload
  systemctl enable silo-serve.service
  systemctl restart silo-serve.service
  i=0
  until curl -fsS --max-time 2 -o /dev/null "$SERVER/healthz" 2>/dev/null; do
    i=$((i + 1)); [ "$i" -le 15 ] || die "silo-serve did not come up on $SERVER (journalctl -u silo-serve)"
    sleep 1
  done
  # The server host is a host too: its own token, unless it already has one that is not the shared one.
  if [ ! -s /etc/silo/token ] || { [ -s /etc/silo/legacy-token ] && cmp -s /etc/silo/token /etc/silo/legacy-token; }; then
    SILO_ENROLL_TOKEN=$(cat /etc/silo/enroll-token) /usr/local/bin/silo join --server "$SERVER" --token-file /etc/silo/token --force \
      || die "the server could not enroll its own host"
  fi
else
  if [ -s "$TMP/token" ]; then (umask 077; cp "$TMP/token" /etc/silo/token.new); mv -f /etc/silo/token.new /etc/silo/token; fi
fi
chown root:silo /etc/silo/token; chmod 0640 /etc/silo/token

# Scan and apply fetch the config from the server; a host still on the shared token only pushes.
if [ "${LEGACY:-no}" = yes ]; then
  echo "SILO_SCAN_ARGS=--push $SERVER $TOKEN_ARGS" > /etc/silo/scan.env
  echo "SILO_APPLY_ARGS=" > /etc/silo/apply.env
else
  echo "SILO_SCAN_ARGS=--server $SERVER $TOKEN_ARGS" > /etc/silo/scan.env
  echo "SILO_APPLY_ARGS=--server $SERVER $TOKEN_ARGS" > /etc/silo/apply.env
fi

# The apply unit may write only the clean: true roots of the config this host fetches
# (one directory per line; a missing one is ignored by the leading "-").
# shellcheck disable=SC2046  # the apply args are meant to word-split
ROOTS=$(/usr/local/bin/silo apply --print-roots --config /etc/silo/silo.yaml --state-dir /var/lib/silo/local $(sed -n 's/^SILO_APPLY_ARGS=//p' /etc/silo/apply.env))
{ echo "[Service]"; for r in $ROOTS; do echo "ReadWritePaths=-$r"; done; } > /etc/systemd/system/silo-apply.service.d/roots.conf
systemctl daemon-reload
systemctl enable --now silo-scan.timer silo-pulse.timer silo-apply.timer
echo "installed role=$ROLE, silo $VERSION. First scan within 15 min, or: systemctl start silo-scan.service"
echo "cleanup check every 5 min; pause it with: systemctl disable --now silo-apply.timer (or mode: paused in fleet.yaml)"
if [ "$ROLE" = server ]; then
  echo "join a host:  curl -fsS http://THIS_HOST:$PORT/install.sh | SILO_ENROLL_TOKEN=\$(sudo cat /etc/silo/enroll-token) sudo --preserve-env=SILO_ENROLL_TOKEN sh -s -- agent"
fi
