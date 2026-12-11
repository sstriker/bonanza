#!/bin/bash
# usage: nobuild.sh <tag>   analysis-only build with BEP; log in out/<tag>.log
R=/home/user/bench92/refgraphs; D=/tmp/claude-0/s/202318017199/scratchpad/distdir
s=$(date +%s)
$R/run_bazel.sh build --nobuild --distdir=$D --distdir=$R/distdir --build_event_json_file=$R/out/bep_$1.json //cmd/bb_storage > $R/out/$1.log 2>&1
echo "rc=$? wall=$(( $(date +%s)-s ))s" >> $R/out/$1.log
