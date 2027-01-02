#!/bin/bash
# train.sh <workspace>: trains hoisted keys with the base binaries from a cold build and edits of two different packages
set -u
B=/home/user/m151; S=$B/scripts; W=$1; G=$B/bin/B; O=$B/out/train-$W; rm -rf $O; mkdir -p $O; . $B/workloads/$W.sh
exec 9> $B/lock; flock -n 9 || exit 1
reset_ws; $S/cluster.sh start $G $O/cluster.log 9>&- || { $S/cluster.sh stop; exit 1; }
cd $DIR; builds=()
b() { $G/bonanza_bazel build $TARGETS > $O/$1.log 2>&1 || { tail -3 $O/$1.log; echo "$1 failed"; }; a=$(grep -oE 'Performing build [^ ]+' $O/$1.log | awk '{print $3}'); r=$(grep -oE 'Got build results [^ ]+' $O/$1.log | awk '{print $4}'); builds+=("$1=$a:$r"); echo "$(date +%T) $1 $a $r"; }
b cold; edit_ws; b edit1; reset_ws
F=$(ls -d s1/*/BUILD.bazel | sed -n 100p); cp $F $O/saved; echo "# Edit." >> $F; b edit2; cp $O/saved $F
rm -f $O/rec.bar; $G/bonanza_bazel record-build-graphs $O/rec.bar "${builds[@]}" 2>&1 | tail -3
$G/bonanza_bazel train-hoisted-keys --remote_hoisted_keys_file=$O/hoisted_keys $O/rec.bar 2>&1 | tail -12
wc -l $O/hoisted_keys; cd $B; $S/cluster.sh stop; echo TRAINDONE
