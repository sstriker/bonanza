#!/bin/bash
# Restart the demo cluster with the binaries in $1 (keeps storage state).
SH=/tmp/claude-0/s/202318017199/scratchpad/selfhost
pkill -f "bonanza_worker|bonanza_builder|bonanza_fetcher|bb_runner|bonanza_storage|bonanza_scheduler|bonanza_browser|/demo.runfiles/"
sleep 3; pkill -9 -f "bonanza_worker|bonanza_builder|bonanza_fetcher|bb_runner|bonanza_storage|bonanza_scheduler|bonanza_browser"
sleep 1; fusermount -u /root/bonanza_demo/bonanza_worker_mount 2>/dev/null
nohup setsid $SH/run_cluster.sh "$1" > $SH/cluster_$(basename $1).log 2>&1 < /dev/null & disown
for i in $(seq 1 30); do [ "$(pgrep -f 'bonanza_|bb_runner' | wc -l)" -ge 15 ] && mount | grep -q bonanza_worker_mount && break; sleep 1; done
echo "processes: $(pgrep -f 'bonanza_|bb_runner' | wc -l), mount: $(mount | grep -c bonanza_worker_mount)"
