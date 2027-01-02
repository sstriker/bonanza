#!/bin/bash
# cluster.sh start <binary dir> <log>: launch the demo cluster with empty storage
# cluster.sh restart-builder <log>: replace the builder by a new process, keeping storage
# cluster.sh stop
B=/home/user/m151; R=$B/run; ST=$R/bonanza_demo
up() { for i in $(seq 1 120); do curl -s --noproxy '*' -o /dev/null http://127.0.0.1:9980/metrics && return 0; sleep 0.5; done; return 1; }
# Builder, fetcher, worker and graph analyzer have connected to the scheduler.
registered() { for i in $(seq 1 90); do [ $(awk '$6=="03" && /scheduler_workers/' /proc/net/unix | wc -l) -ge 4 ] && { sleep 3; return 0; }; sleep 0.5; done; echo 'not registered'; return 1; }
case $1 in
start)
  [ -f $R/pgid ] && { echo "cluster already running"; exit 1; }
  rm -rf $ST; mkdir -p $R
  HOME=$R RUNFILES_DIR=$2/demo.runfiles setsid $2/demo > $3 2>&1 < /dev/null &
  echo $! > $R/pgid
  for i in $(seq 1 120); do [ -S $ST/bonanza_scheduler_clients.sock ] && [ -S $ST/bonanza_storage_frontend.sock ] && grep -q "$ST/bonanza_worker_mount" /proc/mounts && break; grep -q "Fatal error" $3 && { i=120; break; }; sleep 0.5; done
  [ $i -lt 120 ] && up || { echo "cluster did not come up"; grep Fatal $3; exit 1; }
  pgrep -s $(cat $R/pgid) -x bonanza_builder > $R/builder
  registered || exit 1;;
restart-builder)
  P=$(cat $R/builder); mapfile -d '' E < /proc/$P/environ; mapfile -d '' C < /proc/$P/cmdline; X=$(readlink /proc/$P/exe); D=$(readlink /proc/$P/cwd)
  kill -TERM $P; for i in $(seq 1 60); do kill -0 $P 2>/dev/null || break; sleep 0.5; done; kill -KILL $P 2>/dev/null
  (cd $D && exec env -i "${E[@]}" setsid "$X" "${C[@]:1}" >> $2 2>&1 < /dev/null) &
  sleep 1; up || { echo "builder did not come up"; exit 1; }
  pgrep -x bonanza_builder | tail -1 > $R/builder
  registered || exit 1;;
stop)
  [ -f $R/pgid ] || exit 0
  P=$(cat $R/pgid); BP=$(cat $R/builder 2>/dev/null); kill -TERM $BP -- -$P 2>/dev/null; for i in $(seq 1 20); do kill -0 $P 2>/dev/null || break; sleep 0.5; done
  # The storage processes are in process groups of their own, but in the session of the launcher.
  pkill -KILL -s $P; [ -n "$BP" ] && kill -KILL $BP 2>/dev/null; sleep 0.5; umount $ST/bonanza_worker_mount 2>/dev/null; rm -f $R/pgid $R/builder; rm -rf $ST; true;;
esac
