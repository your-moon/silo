#!/usr/bin/env bash
# Reverse install.sh. Keeps /var/lib/silo (scans, pool data) and the silo user
# unless --purge. Safe to run again.
set -euo pipefail
die() { echo "uninstall.sh: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run as root"
PURGE=no
case "${1:-}" in --purge) PURGE=yes ;; "") ;; *) die "usage: uninstall.sh [--purge]" ;; esac

MANIFEST=/var/lib/silo/.install-manifest
USER_CREATED=no
grep -qs '^user_created=yes' "$MANIFEST" && USER_CREATED=yes

for u in silo-apply.timer silo-apply.service silo-pulse.timer silo-pulse.service silo-scan.timer silo-scan.service silo-serve.service; do
  systemctl disable --now "$u" 2>/dev/null || true
  rm -f "/etc/systemd/system/$u"
done
rm -rf /etc/systemd/system/silo-apply.service.d
systemctl daemon-reload
systemctl reset-failed 'silo-*' 2>/dev/null || true
rm -f /usr/local/bin/silo
rm -rf /etc/silo

if [ "$PURGE" = yes ]; then
  rm -rf /var/lib/silo
  if [ "$USER_CREATED" = yes ] && id silo >/dev/null 2>&1; then userdel silo; fi
  if [ "$USER_CREATED" = yes ]; then echo "purged data and removed the silo user"; else echo "purged data (the silo user was not created by install.sh and stays)"; fi
else
  echo "kept /var/lib/silo and the silo user; --purge removes them"
fi
