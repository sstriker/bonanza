#!/bin/sh
# Runs the programs that are part of the runfiles directory, and checks
# that they print what is expected.
set -eu
runfiles="${RUNFILES_DIR:-$0.runfiles}"
[ "$("${runfiles}/$1")" = hello ]
[ "$("${runfiles}/$2")" = 42 ]
