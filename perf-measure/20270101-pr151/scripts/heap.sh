#!/bin/bash
# heap.sh <profile> <binary variant>: flat and cumulative inuse_space
X=$(ls /home/user/m151/bin/$2/demo.runfiles/_main/cmd/bonanza_builder/bonanza_builder_/bonanza_builder)
for m in -flat -cum; do echo "== inuse_space $m"; go tool pprof -top $m -inuse_space -nodecount=${N:-28} $X $1 2>/dev/null | sed 1,4d | sed -E 's/\[go\.shape[^ ]*\]?//; s/bonanza.build\/pkg\///g' | cut -c1-170; done
