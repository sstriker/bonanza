#!/bin/bash
# Parametrised Bonanza-only copy of scratchpad/bench2/bench.sh.
# usage: bench.sh <variant-name> <dir with demo, demo.runfiles, bonanza_bazel> <run-id>
set -u
V=$1; G=$2; RUN=$3
SP=/tmp/claude-0/s/202318017199/scratchpad; SH=$SP/selfhost
B=/home/user/bench92/results/$V-$RUN; mkdir -p $B
SRC=/home/user/selfhost-gate; TARGET=//cmd/bonanza_builder
F=pkg/model/analysis/stable_input_root_path.go
OLD='fmt.Errorf("failed to create command: %w", err)'; NEW='fmt.Errorf("failed to create pwd command: %w", err)'
R=$B/results.txt
change() { sed -i "s|$OLD|$NEW|" $SRC/$F; grep -c "failed to create pwd command" $SRC/$F; }
revert() { sed -i "s|$NEW|$OLD|" $SRC/$F; grep -c "failed to create pwd command" $SRC/$F; }
cpu() { ps -eo times=,args= | awk '$2 ~ /(bonanza_[a-z_]+|bb_runner)$/ {n=split($2,a,"/"); c[a[n]]+=$1} END {for (k in c) printf "%s=%d ", k, c[k]; print ""}'; }
metrics() { for p in 9980 9981; do curl -s --noproxy '*' -m 20 http://127.0.0.1:$p/metrics > $B/metrics_$1_$p.txt 2>/dev/null; done; du -sb /root/bonanza_demo 2>/dev/null | awk -v n=$1 '{print "state_bytes after " n ": " $1}' >> $R; }
timed() { local name=$1; shift; local s=$(date +%s.%N); "$@" > $B/$name.log 2>&1; local rc=$?; local e=$(date +%s.%N)
  printf "%-28s %8.1f s  rc=%d\n" "$name" "$(echo "$e - $s" | bc)" $rc | tee -a $R; }
stop_cluster() {
  # Only match processes launched from this variant's directory, so that Bazel sandboxes are left alone.
  pkill -f "$G/demo"
  for i in $(seq 1 30); do pgrep -f "$G/demo" > /dev/null || break; sleep 1; done
  pkill -9 -f "$G/demo"
  sleep 1; fusermount -u /root/bonanza_demo/bonanza_worker_mount 2>/dev/null; true
}
start_cluster() {
  nohup setsid $SH/run_cluster.sh $G > $B/cluster_$1.log 2>&1 < /dev/null & disown
  for i in $(seq 1 60); do [ "$(pgrep -f "$G/demo" | wc -l)" -ge 11 ] && mount | grep -q bonanza_worker_mount && break; sleep 1; done
  sleep 5; echo "processes after start $1: $(pgrep -f "$G/demo" | wc -l)" >> $R
}
bn() { $SH/selfbuild.sh $G $SRC $TARGET; }
echo "=== $(date -u +%FT%TZ) variant=$V run=$RUN src=$(cd $SRC && git rev-parse --short HEAD) target=$TARGET nproc=$(nproc) df=$(df -BG --output=avail / | tail -1)" | tee -a $R
revert >/dev/null
stop_cluster; rm -rf /root/bonanza_demo; start_cluster cold
echo "cpu start: $(cpu)" >> $R
timed bonanza_cold bn; echo "cpu after cold: $(cpu)" >> $R; metrics cold
timed bonanza_nochange_warm bn; echo "cpu after nochange_warm: $(cpu)" >> $R; metrics nochange_warm
stop_cluster; start_cluster restart
timed bonanza_nochange_after_restart bn; echo "cpu after restart nochange (since restart): $(cpu)" >> $R; metrics nochange_after_restart
change >/dev/null; timed bonanza_single_change bn; echo "cpu after single_change: $(cpu)" >> $R; metrics single_change
revert >/dev/null; timed bonanza_revert bn; echo "cpu after revert: $(cpu)" >> $R; metrics revert
stop_cluster
grep -l "panic:\|goroutine [0-9]* \[running\]" $B/cluster_*.log >> $R 2>/dev/null && echo "PANIC in cluster log" >> $R
echo "=== done $(date -u +%FT%TZ)" | tee -a $R
