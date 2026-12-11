#!/bin/bash
# Bonanza builds Bonanza: run bonanza_bazel (arg 1: dir with bonanza_bazel) in a checkout (arg 2) against the local demo cluster.
set -u
BZ=$1/bonanza_bazel; SRC=$2; shift 2
S=/root/bonanza_demo
cd "$SRC"
exec "$BZ" build \
  --remote_cache=unix://$S/bonanza_storage_frontend.sock \
  --remote_executor=unix://$S/bonanza_scheduler_clients.sock \
  --remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s= \
  --remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI= \
  --remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4= \
  --remote_executor_client_private_key=$SRC/deployments/demo/bonanza_bazel.key.pem \
  --remote_executor_client_certificate_chain=$SRC/deployments/demo/bonanza_bazel.cert.pem \
  --repo_platform_exec_pkix_public_key=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw= \
  --repo_platform_os_arch=amd64 \
  --repo_platform_os_name=linux \
  --repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --repo_env=HTTPS_PROXY=$HTTPS_PROXY \
  --repo_env=GIT_SSL_CAINFO=/root/.ccr/ca-bundle.crt \
  --keep_going \
  "$@"
