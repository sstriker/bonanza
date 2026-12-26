#!/bin/sh
# Kill processes that build actions left behind, such as those of a
# command that exceeded its timeout. bb_runner runs this whenever it
# becomes idle or stops being idle, as user "build".
#
# bb_runner's own cleanProcessTable kills all processes of its user. The
# runners on a worker share one, so it would kill each other's actions.
# Every runner is a systemd service, and processes can't leave its
# control group without privileges. So only look there.
set -u
if [ -z "${CGROUP_PROCS:-}" ]; then
  path=
  while IFS=: read -r id _ p; do [ "$id" != 0 ] || path=$p; done </proc/self/cgroup
  case "$path" in
    */bonanza-runner@*.service) CGROUP_PROCS=/sys/fs/cgroup$path/cgroup.procs ;;
    *) echo "not in the control group of a runner: $path" >&2; exit 1 ;;
  esac
fi
# Processes may start others until they are gone, so repeat. Only use
# shell builtins otherwise: this runs twice for every action.
tries=0
while [ "$tries" -lt 50 ]; do
  found=0
  while read -r pid; do
    # Spare this script and bb_runner, which started it.
    case "$pid" in "$$" | "$PPID") continue ;; esac
    found=1
    kill -9 "$pid" 2>/dev/null
  done <"$CGROUP_PROCS"
  [ "$found" = 1 ] || exit 0
  tries=$(( tries + 1 ))
  sleep 0.05
done
echo "processes left behind can't be killed" >&2
exit 1
