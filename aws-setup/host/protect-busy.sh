#!/bin/bash
# Keep Auto Scaling from terminating this worker while it runs tasks.
# Run by bonanza-protect-busy.service.
#
# bb_autoscaler only sets the number of workers. When that goes down, the
# Auto Scaling group picks which ones to terminate, busy or not. Turn on
# scale-in protection when a task starts, and turn it off once the worker
# has been idle for a while. It doesn't stop Spot interruptions, "ops.sh
# roll-workers" or the maximum lifetime.
#
# Without a scheduler nobody waits for the tasks, and the budget kill
# switch and the idle watchdog must be able to remove all workers. So
# don't protect a worker that hasn't reached the core host for 5 minutes.
set -uo pipefail
: "${WORKER_ASG_NAME:?}" "${INSTANCE_ID:?}" "${CORE_IP:?}"
RUNNERS_DIR=${RUNNERS_DIR:-/var/lib/bonanza-runners}
INTERVAL=${INTERVAL:-5}
IDLE_CHECKS=${IDLE_CHECKS:-3}
CORE_TIMEOUT=${CORE_TIMEOUT:-300}
# Repeat the current state now and then, in case AWS and we disagree.
REFRESH=${REFRESH:-600}

# The directories can't be listed, but every attached build directory
# adds a link. The kernel caches attributes, so ask for fresh ones.
busy() {
  local n
  for n in $(stat --cached=never -c %h "$RUNNERS_DIR"/*/build 2>/dev/null); do
    [ "$n" -le 2 ] || return 0
  done
  return 1
}

core_reachable() { timeout 3 bash -c "</dev/tcp/$CORE_IP/8982" 2>/dev/null; }

state=unknown state_at=0 idle=0 core_seen=$SECONDS
set_protection() { # on|off
  local flag=--protected-from-scale-in
  [ "$1" = on ] || flag=--no-protected-from-scale-in
  if aws autoscaling set-instance-protection --auto-scaling-group-name "$WORKER_ASG_NAME" \
      --instance-ids "$INSTANCE_ID" "$flag" >/dev/null; then
    [ "$state" = "$1" ] || echo "scale-in protection $1"
    state=$1 state_at=$SECONDS
  else
    echo "could not turn scale-in protection $1; will retry" >&2
    state=unknown
  fi
}

while :; do
  if busy; then idle=0; else idle=$(( idle + 1 )); fi
  if core_reachable; then core_seen=$SECONDS; fi
  want=$state
  if [ $(( SECONDS - core_seen )) -ge "$CORE_TIMEOUT" ]; then
    want=off
  elif [ "$idle" = 0 ]; then
    want=on
  elif [ "$idle" -ge "$IDLE_CHECKS" ]; then
    want=off
  fi
  if [ "$want" != unknown ] &&
     { [ "$want" != "$state" ] || [ $(( SECONDS - state_at )) -ge "$REFRESH" ]; }; then
    set_protection "$want"
  fi
  sleep "$INTERVAL"
done
