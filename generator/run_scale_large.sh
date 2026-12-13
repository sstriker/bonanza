#!/bin/sh
# The ~10^7-key points of the scaling series (one at a time: up to ~4 GB each). Results appended to out/scale_<series>.json
cd "$(dirname "$0")"
export GOGC=40   # keeps the Go model near 4 GB at 10^7 keys
python3 -W ignore scale.py go --lib bbs --scales 61 --keep 10000000 >> out/scale_go.log 2>&1
python3 -W ignore scale.py llvmf --lib llvm_full --scales 126 >> out/scale_llvmf.log 2>&1
python3 -W ignore scale.py cpp --lib envoy_full --scales 98 >> out/scale_cpp.log 2>&1
python3 -W ignore scale.py mix --lib bbs --lib bazel --lib ic --lib envoy_full --keys 10000000 --keep 10000000 >> out/scale_mix.log 2>&1
python3 -W ignore scale.py gomix --lib bbs --scales 61 --mix 0.05 >> out/scale_gomix.log 2>&1
echo LARGEDONE >> out/scale_go.log
