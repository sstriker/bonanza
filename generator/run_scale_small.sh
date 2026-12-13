#!/bin/sh
# Scaling series up to ~4M keys (the 10^7 points are run by run_scale_large.sh). Results: out/scale_<series>.json
cd "$(dirname "$0")"
python3 -W ignore scale.py go --lib bbs --scales 1,2,6,12,25 --keep 1000000,10000000 > out/scale_go.log 2>&1
python3 -W ignore scale.py llvmf --lib llvm_full --scales 1,13 --keep 1000000 > out/scale_llvmf.log 2>&1
python3 -W ignore scale.py cpp --lib envoy_full --scales 1,10 > out/scale_cpp.log 2>&1
python3 -W ignore scale.py gomix --lib bbs --scales 6 --mix 0.05 > out/scale_gomix.log 2>&1
python3 -W ignore scale.py mix --lib bbs --lib bazel --lib ic --lib envoy_full --keys 1000000 --keep 1000000 > out/scale_mix.log 2>&1
echo SCALEDONE >> out/scale_go.log
