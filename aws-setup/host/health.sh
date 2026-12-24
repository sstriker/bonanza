#!/bin/bash
# Health check for the core host. deploy.sh and ops.sh run it through SSM
# Run Command; it can also be run by hand on the host.
# Exit status 0 means: every service is active, the ports listen, and
# the scheduler exports the predeclared worker queue.
set -uo pipefail
ok=1
fail() { echo "FAIL: $*"; ok=0; }

if ! systemctl is-active --quiet bonanza-bootstrap.service; then
  fail "bonanza-bootstrap.service is $(systemctl is-active bonanza-bootstrap.service) (journalctl -u bonanza-bootstrap)"
fi
read -r -a units <<<"$(systemctl show -p Wants --value bonanza.target 2>/dev/null)"
[ "${#units[@]}" -gt 0 ] || fail "bonanza.target has no units (setup-core.sh did not run)"
for u in "${units[@]}"; do
  case $u in bonanza-autoscaler.service) continue ;; esac
  systemctl is-active --quiet "$u" || fail "$u is $(systemctl is-active "$u")"
done

listening=$(ss -Htln 2>/dev/null | awk '{ print $4 }')
for p in 8980 8981 8982 9090; do
  grep -Eq "[:.]$p\$" <<<"$listening" || fail "nothing listens on port $p"
done

# The predeclared queue exports its counters from scheduler start.
key=$(sed -n 's/^WORKER_PLATFORM_PUBLIC_KEY=//p' /etc/bonanza/bonanza.env 2>/dev/null)
metrics=$(curl -sf http://127.0.0.1:9985/metrics || true)
if ! grep -F "bonanza_scheduler_in_memory_build_queue_tasks_scheduled_total{" <<<"$metrics" |
    grep -F "pkix_public_key=\"$key\"" >/dev/null; then
  fail "scheduler does not export the predeclared worker queue"
fi

if systemctl is-failed --quiet bonanza-autoscaler.service; then
  fail "last bb_autoscaler run failed (journalctl -u bonanza-autoscaler)"
fi

if [ "$ok" = 1 ]; then
  echo "OK: core services healthy, release $(basename "$(readlink -f /opt/bonanza/current)")"
  exit 0
fi
exit 1
