#!/bin/bash
# usage: replay_edit.sh <prefix>      (env BAZEL, OB select binary and output base; see run_bazel.sh)
# Replays the edit sequence of bench92/scripts/record.sh (cold, edit1, edit2, noop on pkg/util/error_logger.go)
# and dumps the Skyframe graph after each build. Dumps are parsed on the fly; no text is kept.
R=/home/user/bench92/refgraphs; D=/tmp/claude-0/s/202318017199/scratchpad/distdir; P=$1; F=pkg/util/error_logger.go
cd $R/bb-storage && git checkout -q -- $F
for step in cold edit1 edit2 noop; do
  case $step in
    edit1) printf '\nvar _ = "edit1"\n' >> $F ;;
    edit2) printf '\nvar _ = "edit2"\n' >> $F ;;
  esac
  s=$(date +%s)
  $R/run_bazel.sh build --jobs=4 --distdir=$D --distdir=$R/distdir --build_event_json_file=$R/out/bep_${P}_$step.json //cmd/bb_storage > $R/out/${P}_$step.log 2>&1
  echo "$P $step rc=$? wall=$(( $(date +%s)-s ))s $(grep -o '[0-9,]* processes.*' $R/out/${P}_$step.log | tail -1)" | tee -a $R/out/${P}_summary.txt
  $R/run_bazel.sh dump --skyframe=deps 2>/dev/null | python3 $R/parse_dump.py $R/out/${P}_$step.sky.pkl.gz | head -1
done
git checkout -q -- $F
