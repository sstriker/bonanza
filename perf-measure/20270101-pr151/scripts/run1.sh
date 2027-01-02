#!/bin/bash
# run1.sh <label> <binary dir> <maximumResidentKeys> <maximumAwaitingUploadKeys> <rep> <workload>
# One run on a fresh cluster: a cold build, then an incremental build after an edit, each on a new builder process.
# NOREC=1 skips recording the graphs, COLDONLY=1 the incremental build. PROF=1 keeps heap and CPU profiles. Appends to results.tsv (or $RESULTS).
set -u
L=$1; G=$2; export MEASURE_RESIDENT=$3 MEASURE_AWAITING=$4 MEASURE_BUFFERED=${BUF:-2000000000} MEASURE_PARSED=${PARSED:-1000000000}; N=$5; W=$6; B=/home/user/m151; S=$B/scripts
exec 9> $B/lock; flock -n 9 || { echo 'another run is active'; exit 1; }
O=$B/out/$W-$L-$N; rm -rf $O; mkdir -p $O; R=${RESULTS:-$B/results.tsv}
. $B/workloads/$W.sh   # defines DIR, TARGETS, reset_ws, edit_ws
reset_ws
$S/cluster.sh start $G $O/cluster.log 9>&- || { $S/cluster.sh stop; echo "$W $L $N cluster failed"; exit 1; }
SES=$(cat $B/run/pgid)
cput() { cat $(echo "$@" | tr ' ' '\n' | sed 's|.*|/proc/&/stat|') 2>/dev/null | awk '{sub(/.*\) /,""); s+=$12+$13} END {printf "%.2f", s/100}'; }
step() {
  local P=$(cat $B/run/builder) c0 c1 o0 o1 t0 t1 rc
  local OT=$(pgrep -s $SES | grep -vx $P)
  echo 5 > /proc/$P/clear_refs; rm -f $O/$1.stop
  python3 $S/sample.py $P $O/$1 ${PROF:+prof} 2> $O/$1.sample.err & local SP=$!
  if [ -n "${PROF:-}" ]; then (curl -s --noproxy '*' -o $O/$1.cpu.pb.gz "http://127.0.0.1:9980/debug/pprof/profile?seconds=${CPUPROF:-60}") & fi
  c0=$(cput $P); o0=$(cput $OT); t0=$(date +%s.%N)
  (cd $DIR && exec timeout ${TMO:-3600} $G/bonanza_bazel build $TARGETS) > $O/$1.log 2>&1; rc=$?
  t1=$(date +%s.%N); c1=$(cput $P); o1=$(cput $OT); touch $O/$1.stop; wait $SP
  local out=$(grep -o 'MEASURE outcomes .*' $O/cluster.log | sed -n "$2p" | awk '{print $3"/"$5}')
  python3 - $W $1 $L $N $rc $t0 $t1 $c0 $c1 $o0 $o1 "${out:-none}" $O/$1.peaks.json >> $R <<'P'
import sys,json
a=sys.argv[1:]; d=json.load(open(a[12])); p=d['peaks']; l=d['last']
t0,t1,c0,c1,o0,o1=map(float,a[5:11]); M=1e6
print('\t'.join(map(str,a[:5]+['%.1f'%(t1-t0),'%.1f'%(c1-c0),'%.1f'%(o1-o0),'%.0f'%(p['VmHWM']/M),'%.0f'%(p['heap_inuse']/M),'%.0f'%(p['next_gc']/2/M)]+[int(l.get(k,0)) for k in('created','computed','compute_calls','completed_total','uploads','peak_unevaluated','peak_awaiting','peak_listed','paused')]+[a[11]])))
P
  tail -1 $R
}
step cold 1
[ $(tail -1 $R | cut -f5) = 0 ] || { tail -3 $O/cold.log | cut -c1-600; $S/cluster.sh stop; exit 1; }
if [ -z "${COLDONLY:-}" ]; then
  $S/cluster.sh restart-builder $O/cluster.log 9>&- || { $S/cluster.sh stop; exit 1; }
  edit_ws; step edit 2
  # Not timed: record both build graphs, so that values and dependencies can be compared per key.
  rb() { echo "$1=$(grep -oE 'Performing build [^ ]+' $O/$1.log | awk '{print $3}'):$(grep 'Got build results' $O/$1.log | sed -E 's/.*\(result ([^)]+)\).*/\1/; s/.*Got build results ([^ ]+).*/\1/')"; }
  if [ -z "${NOREC:-}" ]; then
  (cd $DIR && timeout 1200 $G/bonanza_bazel record-build-graphs $O/rec.bar $(rb cold) $(rb edit)) > $O/rec.log 2>&1 || echo "recording failed"
  (cd $DIR && MEASURE_DUMP=$O/graph $B/bin/L/bonanza_bazel train-hoisted-keys $O/rec.bar) >> $O/rec.log 2>&1 || echo "dump failed"
  fi
  reset_ws
fi
$S/cluster.sh stop
