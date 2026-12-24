#!/usr/bin/env bash
# Runs inside the container for "bonanza-dev outputs": connects to the
# cluster, downloads a build's output files and disconnects again. Starts
# the core host if it is stopped (it holds the storage).
#   outputs.sh STACK ACTION:RESULTS DIRECTORY
set -euo pipefail
stack=$1 build=$2 dir=$3
client=$HOME/cc-bonanza/bin/bonanza_bazel
up=$HOME/cc-bonanza/aws-setup/client/bonanza-up
export AWS_PROFILE=${AWS_PROFILE:-bonanza-admin}
# Tunnel state of our own, so that tunnels opened by other containers
# (which share the home volume) are left alone.
export XDG_CACHE_HOME=/tmp/cache
die() { echo "outputs: $*" >&2; exit 1; }
[ -x "$client" ] || die "$client is missing"
aws sts get-caller-identity >/dev/null 2>&1 || die "not signed in to AWS. Run: bonanza-dev login"
close() { trap '' INT TERM; "$up" --stack "$stack" --down || echo "outputs: couldn't close the tunnels; AWS closes them after 20 quiet minutes" >&2; }
trap close EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
"$up" --stack "$stack"
cd /tmp # so that no project's .bazelrc is picked up
mkdir -p "$(dirname "$dir")"
"$client" --bazelrc="$XDG_CACHE_HOME/bonanza-aws/$stack/bonanzarc" download-outputs "$build" "$dir"
