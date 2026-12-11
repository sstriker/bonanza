#!/bin/bash
# pbuild.sh <workspace dir> <out dir> <tag> <build args and targets...>
# One build with the patched Bazel, then a parsed Skyframe dump: <out>/<tag>.sky.pkl.gz, log <out>/<tag>.log,
# BEP reduced to the build metrics event in <out>/bep_<tag>.json (the full stream carries the client environment).
R=/home/user/bench92/refgraphs; W=$1; O=$2; T=$3; shift 3
D=/tmp/claude-0/s/202318017199/scratchpad/distdir
mkdir -p $O; s=$(date +%s)
$R/pbazel.sh $W build --distdir=$D --distdir=$R/distdir --build_event_json_file=$O/bep_$T.full.json "$@" > $O/$T.log 2>&1; rc=$?
echo "$T rc=$rc wall=$(( $(date +%s)-s ))s $(grep -o '[0-9,]* process.*' $O/$T.log | tail -1)" | tee -a $O/summary.txt
python3 - $O/bep_$T.full.json $O/bep_$T.json <<'P'
import sys, json
keep = []
try:
    for l in open(sys.argv[1]):
        o = json.loads(l)
        if 'buildMetrics' in o: keep.append({'buildMetrics': o['buildMetrics']})
        elif 'finished' in o: keep.append({'finished': o['finished']})
except FileNotFoundError: pass
json.dump(keep, open(sys.argv[2], 'w'), indent=1)
P
rm -f $O/bep_$T.full.json
grep -v "JAVA_TOOL_OPTIONS\|_JAVA_OPTIONS\|proxy" $O/$T.log > $O/$T.log.tmp; mv $O/$T.log.tmp $O/$T.log
$R/pbazel.sh $W dump --skyframe=deps 2>/dev/null | python3 $R/parse_dump.py $O/$T.sky.pkl.gz | head -1 | tee -a $O/summary.txt
exit $rc
