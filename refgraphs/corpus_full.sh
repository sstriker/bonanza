#!/bin/bash
# corpus_full.sh <name> <commits back> <targets...>
# Like corpus.sh, but full builds (execution nodes and action digests) of a narrowed target set, for the
# source-edit replay: HEAD~N built cold, then each first-parent commit up to HEAD in order, one server, patched Bazel.
# After each build: parsed Skyframe dump, reduced BEP, then aquery of deps(set(targets)).
# Output: corpus/out_<name>_full/{s00_<hash>,...}.sky.pkl.gz, aq_<step>.json.gz, bep_<step>.json, steps.txt
# env: OB (output base), EXTRA (extra build flags, e.g. --jobs=4)
R=/home/user/bench92/refgraphs; N=$1; BACK=$2; shift 2; T="$*"
W=$R/corpus/$N; O=$R/corpus/out_${N}_full; D=/tmp/claude-0/s/202318017199/scratchpad/distdir
mkdir -p $O; cd $W || exit 1
[ -f $O/head.txt ] || git rev-parse HEAD > $O/head.txt
H=$(cat $O/head.txt); echo "$T" > $O/targets.txt
i=0
for c in $(git rev-list --first-parent --reverse -n $((BACK+1)) $H); do
  s=$(printf 's%02d_%s' $i ${c:0:9}); i=$((i+1))
  [ -f $O/aq_$s.json.gz ] && continue
  git checkout -qf --detach $c || break
  echo "$s $c $(git log -1 --format='%cI' $c)" >> $O/steps.txt
  $R/pbuild.sh $W $O $s --keep_going $EXTRA $T; rc=$?
  $R/pbazel.sh $W aquery --distdir=$D --distdir=$R/distdir --keep_going $EXTRA --output=jsonproto "deps(set($T))" 2> $O/aq_$s.log | gzip > $O/aq_$s.json.gz
  grep -v "JAVA_TOOL_OPTIONS\|_JAVA_OPTIONS\|proxy" $O/aq_$s.log | tail -5 > $O/aq_$s.log.tmp; mv $O/aq_$s.log.tmp $O/aq_$s.log
  ls -la $O/aq_$s.json.gz | awk '{print "aquery bytes (gz): " $5}' | tee -a $O/summary.txt
  [ $i = 1 ] && [ $rc != 0 ] && [ "${FORCE:-0}" != 1 ] && { echo "base build failed (rc=$rc); stopping. FORCE=1 to continue"; break; }
done
git checkout -qf --detach $H
du -sh ${OB:-$R/ob_$N} | tee -a $O/summary.txt
echo CORPUSDONE
