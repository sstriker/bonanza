#!/bin/bash
# run1.sh <label> <binary dir> <run id> <suite: stress|abseil>: one run on a fresh cluster; appends to results.tsv
set -u
L=$1; G=$2; N=$3; SUITE=$4; B=/home/user/bench; O=$B/out/$SUITE-$L-$N; mkdir -p $O
ABSL="//absl/strings //absl/strings:cord //absl/container:flat_hash_map //absl/container:btree //absl/synchronization //absl/status:statusor //absl/log //absl/flags:parse //absl/random //absl/time"
$B/cluster.sh start $G $O/cluster.log || { $B/cluster.sh stop; exit 1; }
P=$(pgrep -s $(cat $B/run/pgid) -x bonanza_builder); SES=$(cat $B/run/pgid)
cpu() { awk '{sub(/.*\) /,""); print ($12+$13)/100}' /proc/$P/stat; }
others() { cat $(pgrep -s $SES | grep -vx $P | sed 's|.*|/proc/&/stat|') 2>/dev/null | awk '{sub(/.*\) /,""); s+=$12+$13} END {print s/100}'; }
gc() { curl -s --noproxy '*' http://127.0.0.1:9980/metrics | awk '/^go_gc_duration_seconds_count/{a=$2} /^go_memstats_alloc_bytes_total/{b=$2} /^go_memstats_mallocs_total/{c=$2} /^go_memstats_next_gc_bytes/{d=$2} END{printf "%d %d %d %d\n",a,b,c,d}'; }
step() { # name project targets
  local c0=$(cpu) o0=$(others); echo 5 > /proc/$P/clear_refs; local t0=$(date +%s.%N)
  if [ -n "${PROF:-}" ]; then rm -f $O/$1.done; (k=0; while [ ! -e $O/$1.done ]; do k=$((k+1)); curl -s --noproxy '*' -o $O/$1.$k.pb.gz "http://127.0.0.1:9980/debug/pprof/profile?seconds=10"; done) & fi
  local g0=$(gc)
  (cd $B/src/$2 && exec $G/bonanza_bazel build $3) 2>&1 | python3 -u -I $B/ts.py > $O/$1.log; local rc=${PIPESTATUS[0]}
  local t1=$(date +%s.%N) c1=$(cpu) o1=$(others) rss=$(awk '/VmHWM/{print $2/1024}' /proc/$P/status)
  echo "$SUITE $1 $L $N $rc $(echo "$t0 $t1 $c0 $c1 $o0 $o1" | awk '{printf "%.2f %.2f %.2f",$2-$1,$4-$3,$6-$5}') $rss $(awk '/Performing build/{print '$t1'-$1; exit}' $O/$1.log)" | tr ' ' '\t' | tee -a $B/gc-globs.tsv
  echo "$1 $L $N $g0 $(gc)" >> $B/gc.txt
  [ -z "${PROF:-}" ] || { touch $O/$1.done; wait; }
}
if [ $SUITE = globsprof ]; then
  F2=$B/src/globs/data/BUILD.bazel; reset() { sed -i 's/"nonexistent[a-z0-9]*_%d/"nonexistent_%d/' $F2; }
  reset; step globs_cold globs //data/...
  for e in 1 2 3 4 5 6 7 8; do reset; sed -i "s/\"nonexistent_%d/\"nonexistent${e}_%d/" $F2; step globs_edit$e globs //data/...; done
  reset
elif [ $SUITE = stress ]; then
  F1=$B/src/stress/data/BUILD.bazel; F2=$B/src/globs/data/BUILD.bazel
  reset() { sed -i 's/"nonexistent[a-z0-9]*\/\*\*"/"nonexistent\/**"/' $F1; sed -i 's/"nonexistent[a-z0-9]*_%d/"nonexistent_%d/' $F2; }
  reset
  step files_cold stress //data/...; step files_warm stress //data/...
  sed -i 's/"nonexistent\/\*\*"/"nonexistent1\/**"/' $F1; step files_edit stress //data/...
  step globs_cold globs //data/...; step globs_warm globs //data/...
  for e in 1 2 3; do reset; sed -i "s/\"nonexistent_%d/\"nonexistent${e}_%d/" $F2; step globs_edit$e globs //data/...; done
  reset
elif [ $SUITE = bonanza ]; then
  W=$B/src/bonanza; F=$W/pkg/model/analysis/BUILD.bazel; T=${TARGETS:-//cmd/bonanza_builder}; (cd $W && git checkout -q pkg)
  step cold bonanza "$T"; step warm bonanza "$T"
  for e in 1 2 3; do echo "# Edit $e." >> $F; step edit$e bonanza "$T"; done
  (cd $W && git checkout -q pkg)
else
  F=$B/src/abseil/absl/strings/BUILD.bazel; (cd $B/src/abseil && git checkout -q absl)
  step cold abseil "$ABSL"; step warm abseil "$ABSL"
  for e in 1 2 3; do echo "# Edit $e." >> $F; step edit$e abseil "$ABSL"; done
  (cd $B/src/abseil && git checkout -q absl)
fi
curl -s --noproxy '*' -o $O/allocs.pb.gz http://127.0.0.1:9980/debug/pprof/allocs
tr '\0' '\n' < /proc/$P/environ | grep -E '^GO(GC|MEMLIMIT)=' > $O/env.txt
$B/cluster.sh stop
