#!/bin/sh
# Prints the contents of two files in the runfiles directory on a single
# line.
set -eu
runfiles="${RUNFILES_DIR:-$0.runfiles}"
echo "$(cat "${runfiles}/$1")" "$(cat "${runfiles}/$2")"
