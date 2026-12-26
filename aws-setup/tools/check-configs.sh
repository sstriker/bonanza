#!/usr/bin/env bash
# Check config/*.jsonnet against the configuration messages of the
# binaries they are for, with the environment the hosts set up and
# freshly generated throwaway keys.
#
#   tools/check-configs.sh BONANZA_GIT_DIR [REF]
#
# Builds tools/configcheck inside an export of REF (default upstream/main)
# of the Bonanza repository: it needs that tree's checked-in .pb.go files
# and Go module dependencies, but not Bazel. Needs Go, git and openssl.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
aws_dir=$(dirname "$here")
[ $# -ge 1 ] || { echo "usage: $0 BONANZA_GIT_DIR [REF]" >&2; exit 2; }
repo=$1
ref=${2:-upstream/main}
BB_AUTOSCALER_COMMIT=9e8d8bec87763a812f3817a8df57155314e9688a

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
src=$work/src
mkdir -p "$src"
git -C "$repo" archive "$ref" go.mod go.sum pkg | tar -x -C "$src"
mkdir -p "$src/internal/configcheck/bb_autoscaler"
cp "$here/configcheck/main.go" "$src/internal/configcheck/"
if [ -n "${BB_AUTOSCALER_DIR:-}" ]; then
  cp "$BB_AUTOSCALER_DIR/pkg/proto/configuration/bb_autoscaler/bb_autoscaler.pb.go" "$src/internal/configcheck/bb_autoscaler/"
else
  git clone --quiet https://github.com/buildbarn/bb-autoscaler.git "$work/bb-autoscaler"
  git -C "$work/bb-autoscaler" checkout --quiet "$BB_AUTOSCALER_COMMIT"
  cp "$work/bb-autoscaler/pkg/proto/configuration/bb_autoscaler/bb_autoscaler.pb.go" "$src/internal/configcheck/bb_autoscaler/"
fi
(cd "$src" && GOFLAGS=-mod=mod go build -o "$work/configcheck" ./internal/configcheck)

# Configs and throwaway keys, laid out as on the hosts.
conf=$work/config
mkdir -p "$conf/keys"
cp "$aws_dir"/config/*.jsonnet "$aws_dir"/config/*.libsonnet "$conf/"
# shellcheck source=../lib/admin.sh
. "$aws_dir/lib/admin.sh"
make_keys "$conf/keys"
worker_pub=$(cat "$conf/keys/worker-platform.pub")

status=0
echo "== core host"
(
  export HOSTNAME=core NCPU=8 AWS_REGION=eu-west-1 WORKER_ASG_NAME=bonanza-workers
  export WORKERS_PER_INSTANCE=16 WORKER_PLATFORM_PUBLIC_KEY=$worker_pub
  export SHARDS_PER_REPLICA=1 SHARD_BLOB_BYTES=58000000000 BUILDER_INDEX=2
  export SCRATCH_DIR=/mnt/nvme/bonanza BUILDER_FILEPOOL_BYTES=50000000000 FETCHER_FILEPOOL_BYTES=50000000000
  for shard in a0 a3; do
    SHARD_NAME=$shard "$work/configcheck" "$conf/bonanza_storage_shard.jsonnet"
  done
  SHARDS_PER_REPLICA=4 "$work/configcheck" "$conf/bonanza_storage_frontend.jsonnet"
  "$work/configcheck" "$conf"/bonanza_storage_frontend.jsonnet "$conf"/bonanza_scheduler.jsonnet \
    "$conf"/bonanza_builder.jsonnet "$conf"/bonanza_fetcher.jsonnet "$conf"/bonanza_browser.jsonnet \
    "$conf"/bb_autoscaler.jsonnet
) || status=1
echo "== worker, with and without instance store"
(
  export HOSTNAME=worker INSTANCE_ID=i-0123456789abcdef0 NCPU=16 CORE_IP=10.42.1.10
  export SCRATCH_DIR=/mnt/nvme/bonanza FILEPOOL_BYTES=200000000000 BUILD_USER_ID=2000
  export BUILD_GROUP_ID=2000 BUILD_HOME=/home/build RUNNER_INDEX=3
  LOCAL_STORE_BYTES=450000000000 "$work/configcheck" "$conf"/bonanza_worker.jsonnet "$conf"/bb_runner.jsonnet
  LOCAL_STORE_BYTES=0 "$work/configcheck" "$conf"/bonanza_worker.jsonnet
) || status=1
if [ -n "${CONFIGCHECK_DUMP:-}" ]; then
  (
    export WORKER_PLATFORM_PUBLIC_KEY=$worker_pub WORKER_ASG_NAME=bonanza-workers WORKERS_PER_INSTANCE=16 AWS_REGION=eu-west-1
    "$work/configcheck" "$conf"/bb_autoscaler.jsonnet
  )
fi
exit "$status"
