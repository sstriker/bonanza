#!/bin/bash
# MEASUREMENT ONLY. scale.sh <workspace> <outdir> [phases]: step 7 of docs/query-design.md on a workspace
# written by wsgen.py. QM_BIN: directory holding demo, demo.runfiles and bonanza_bazel.
# T is the top-level targets of every stratum (meta.json), x the edit target. Phases (default "A B"):
#  A  fresh cluster; deps(T) cold; again; deps(T - //zz:a) as a new query (with a CPU profile of the
#     builder); rdeps(T, x) as a new query; edit x's BUILD file; deps(T); rdeps(T, x); revert.
#  B  fresh cluster; rdeps(T, x) cold.
set -u
D=$(cd "$(dirname "$0")" && pwd)
W=$1; O=$2; PHASES=${3:-A B}
BIN=${QM_BIN:?set QM_BIN}; BZ=$BIN/bonanza_bazel
mkdir -p $O
meta() { python3 -c "import json,sys; m=json.load(open('$W/meta.json')); print(eval(sys.argv[1]))" "$1"; }
T="$(meta "' + '.join(m['top'])")"; X=$(meta "m['edit_target']"); F=$W/$(meta "m['edit_build_file']"); XN=$(meta "m['edit_name']")
edit() { python3 - "$F" "$XN" <<'EOF'
import sys
p, n = sys.argv[1:]
s = open(p).read()
old = '\nn(\n    name = "%s",\n' % n
assert s.count(old) == 1
open(p, 'w').write(s.replace(old, old + '    tags = ["qm-edit"],\n'))
EOF
}
revert() { sed -i '/    tags = \["qm-edit"\],/d' "$F"; }
run() { timeout 10800 python3 $D/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1 | cut -c1-200; }
profile() { # profile <seconds> <file>: CPU profile of the builder while a query runs
  curl -s --noproxy '*' -m $(($1 + 30)) -o "$2" "http://127.0.0.1:9980/debug/pprof/profile?seconds=$1"; }
revert
for P in $PHASES; do case $P in
A)
  $D/cluster.sh fresh
  run A.deps.cold query "deps($T)"
  run A.deps.repeat query "deps($T)"
  (profile ${QM_PROFILE_SECONDS:-60} $O/A.deps.new.pprof) & PP=$!
  run A.deps.new query "deps($T - //zz:a)"
  wait $PP
  run A.rdeps.new query "rdeps($T, $X)"
  edit
  run A.deps.edit query "deps($T)"
  run A.rdeps.edit query "rdeps($T, $X)"
  revert;;
B)
  $D/cluster.sh fresh
  run B.rdeps.cold query "rdeps($T, $X)";;
esac; done
$D/cluster.sh stop
echo SCALEDONE $O
