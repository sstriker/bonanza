#!/usr/bin/env bash
# Build a release for the AWS deployment.
#
#   release/build-release.sh CHECKOUT OUTDIR
#
# CHECKOUT is a Bonanza source tree. Runs on linux/amd64 (the hosts run
# Ubuntu 24.04 amd64; build on Ubuntu 24.04 so that any dynamically
# linked binary finds the same glibc). Needs Bazel (bazelisk), Go 1.24.7+
# for bb_autoscaler, git and curl.
#
# OUTDIR receives:
#   bonanza.tar.gz             bin/  config/  host/  VERSION
#   bonanza.tar.gz.sha256      checked by the hosts before unpacking
#   bonanza_bazel-linux-amd64  client, downloaded by client/bonanza-up
#   NAME                       release name (the commit, "-dirty" if modified)
#
# Environment: BAZEL (default bazel), BAZEL_FLAGS (extra flags),
# RELEASE_NAME (override the name).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
aws_dir=$(dirname "$here")
[ $# -eq 2 ] || { echo "usage: $0 CHECKOUT OUTDIR" >&2; exit 2; }
checkout=$(cd "$1" && pwd)
mkdir -p "$2"
out=$(cd "$2" && pwd)
BAZEL=${BAZEL:-bazel}
read -r -a bazel_flags <<<"${BAZEL_FLAGS:-}"

# Pinned third-party pieces.
BB_AUTOSCALER_REPO=https://github.com/buildbarn/bb-autoscaler.git
BB_AUTOSCALER_COMMIT=9e8d8bec87763a812f3817a8df57155314e9688a
PROMETHEUS_VERSION=3.17.0
PROMETHEUS_SHA256=9a73a05033c76ccec9dba2285eabdd897d347186908fa79417356f915fdb9427
NODE_EXPORTER_VERSION=1.13.1
NODE_EXPORTER_SHA256=5c00c5234f1ee45900b25539a5a0ab82146a098c15c16a4ec3bc855b597a6477

[ "$(uname -s)/$(uname -m)" = Linux/x86_64 ] || { echo "build on linux/amd64" >&2; exit 1; }

if [ -n "${RELEASE_NAME:-}" ]; then
  name=$RELEASE_NAME
else
  name=$(git -C "$checkout" rev-parse HEAD)
  git -C "$checkout" diff --quiet HEAD -- || name=$name-dirty
fi
case $name in *[!0-9A-Za-z._-]*|'') echo "bad release name: $name" >&2; exit 1 ;; esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
stage=$work/stage
mkdir -p "$stage/bin" "$stage/config" "$stage/host"

# 1. Bonanza binaries and bb_runner, with Bazel.
targets=(
  //cmd/bonanza_storage_frontend //cmd/bonanza_storage_shard //cmd/bonanza_scheduler
  //cmd/bonanza_builder //cmd/bonanza_fetcher //cmd/bonanza_browser //cmd/bonanza_worker
  //cmd/bonanza_bazel @com_github_buildbarn_bb_remote_execution//cmd/bb_runner
)
(
  cd "$checkout"
  "$BAZEL" build -c opt "${bazel_flags[@]+"${bazel_flags[@]}"}" "${targets[@]}"
  for t in "${targets[@]}"; do
    f=$("$BAZEL" cquery -c opt "${bazel_flags[@]+"${bazel_flags[@]}"}" --output=files "$t" 2>/dev/null | head -n 1)
    [ -f "$f" ] || { echo "no output for $t" >&2; exit 1; }
    install -m 0755 "$f" "$stage/bin/$(basename "$f")"
  done
)

# 2. bb_autoscaler, pinned.
git clone --quiet "$BB_AUTOSCALER_REPO" "$work/bb-autoscaler"
git -C "$work/bb-autoscaler" checkout --quiet "$BB_AUTOSCALER_COMMIT"
(cd "$work/bb-autoscaler" && CGO_ENABLED=0 go build -trimpath -o "$stage/bin/bb_autoscaler" ./cmd/bb_autoscaler)

# 3. Prometheus and node_exporter, pinned and checked.
curl -sSfL -o "$work/prometheus.tar.gz" \
  "https://github.com/prometheus/prometheus/releases/download/v$PROMETHEUS_VERSION/prometheus-$PROMETHEUS_VERSION.linux-amd64.tar.gz"
echo "$PROMETHEUS_SHA256  $work/prometheus.tar.gz" | sha256sum --check --strict --quiet
tar -xzf "$work/prometheus.tar.gz" -C "$work" "prometheus-$PROMETHEUS_VERSION.linux-amd64/prometheus"
install -m 0755 "$work/prometheus-$PROMETHEUS_VERSION.linux-amd64/prometheus" "$stage/bin/prometheus"
curl -sSfL -o "$work/node_exporter.tar.gz" \
  "https://github.com/prometheus/node_exporter/releases/download/v$NODE_EXPORTER_VERSION/node_exporter-$NODE_EXPORTER_VERSION.linux-amd64.tar.gz"
echo "$NODE_EXPORTER_SHA256  $work/node_exporter.tar.gz" | sha256sum --check --strict --quiet
tar -xzf "$work/node_exporter.tar.gz" -C "$work" "node_exporter-$NODE_EXPORTER_VERSION.linux-amd64/node_exporter"
install -m 0755 "$work/node_exporter-$NODE_EXPORTER_VERSION.linux-amd64/node_exporter" "$stage/bin/node_exporter"

# 4. Configuration and host scripts from this directory.
install -m 0644 "$aws_dir"/config/*.jsonnet "$aws_dir"/config/*.libsonnet \
  "$aws_dir/config/prometheus-rules.yml" "$stage/config/"
cp -R "$aws_dir/host/." "$stage/host/"
chmod 0755 "$stage"/host/*.sh
cat >"$stage/VERSION" <<EOF
name: $name
bonanza: $(git -C "$checkout" rev-parse HEAD)
bb-autoscaler: $BB_AUTOSCALER_COMMIT
prometheus: $PROMETHEUS_VERSION
node_exporter: $NODE_EXPORTER_VERSION
built: $(date -u +%Y-%m-%dT%H:%M:%SZ)
EOF

# 5. Package.
tar --sort=name --owner=0 --group=0 --numeric-owner -czf "$out/bonanza.tar.gz" -C "$stage" .
(cd "$out" && sha256sum bonanza.tar.gz >bonanza.tar.gz.sha256)
install -m 0755 "$stage/bin/bonanza_bazel" "$out/bonanza_bazel-linux-amd64"
echo "$name" >"$out/NAME"
echo "release $name in $out:"
ls -l "$out"
