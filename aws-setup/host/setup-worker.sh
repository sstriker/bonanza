#!/bin/bash
# Per-boot setup of a worker. bonanza-bootstrap (from the launch
# template's cloud-init user data) runs this from the current release.
# Workers are disposable: everything lives on instance store or tmpfs.
#
# 1. Mount instance-store NVMe at /mnt/nvme (RAID 0 over several).
# 2. Fetch the worker platform key and the builder's certificate.
# 3. Render /etc/bonanza/bonanza.env and start bonanza-worker.target
#    (one bb_runner per vCPU as the unprivileged build user, bonanza_worker as root
#    for FUSE).
set -euo pipefail
# shellcheck source=/dev/null
. /etc/bonanza/bootstrap.env
export AWS_REGION AWS_DEFAULT_REGION="$AWS_REGION" PATH="$PATH:/snap/bin"
release=$(readlink -f /opt/bonanza/current)
# shellcheck source=lib.sh
. "$release/host/lib.sh"

config=$(stack_config)
cfg() { jq -er --arg k "$1" '.[$k]' <<<"$config"; }

getent group bonanza >/dev/null || groupadd --system bonanza
# Build actions run as this user. Fixed IDs, so that they are the same
# on every worker.
getent group build >/dev/null || groupadd --gid 2000 build
id build >/dev/null 2>&1 ||
  useradd --uid 2000 --gid build --create-home --home-dir /home/build --shell /bin/bash build

modprobe fuse || true
restrict_build_user "$(cfg coreIp)"

# Let build actions create user namespaces, for sandboxes and tests that
# need them. Ubuntu 24.04 blocks this for programs without an AppArmor
# profile. It exposes more of the kernel to build actions; the core host
# keeps the restriction. The firewall above matches the user ID, so take
# away the build user's extra ID range: with it, a process in a namespace
# could run under another ID and get past the firewall.
sed -i '/^build:/d' /etc/subuid /etc/subgid
userns=/proc/sys/kernel/apparmor_restrict_unprivileged_userns
[ ! -e "$userns" ] || echo 0 >"$userns"

# 1. Scratch space: file pool and the local object store (read cache).
scratch=$(setup_scratch)
install -d -m 0700 "$scratch/bonanza" "$scratch/bonanza/local_store"
scratch_bytes=$(fs_bytes "$scratch")
if [ "$scratch" = /mnt/nvme ]; then
  filepool_bytes=$(( scratch_bytes / 4 ))
  local_store_bytes=$(( scratch_bytes / 2 ))
else
  filepool_bytes=$(( scratch_bytes / 10 ))
  local_store_bytes=0
fi
[ "$filepool_bytes" -le 200000000000 ] || filepool_bytes=200000000000
# One build directory and bb_runner per vCPU (bonanza-runner@.service).
# /var/lib/bonanza is where every runner sees its own.
install -d -m 0755 /var/lib/bonanza /var/lib/bonanza-runners
runners=()
for i in $(seq 0 $(( $(nproc) - 1 ))); do
  install -d -m 0755 "/var/lib/bonanza-runners/$i" "/var/lib/bonanza-runners/$i/build"
  runners+=("bonanza-runner@$i.service")
done

# 2. Keys and configuration files.
conf=/etc/bonanza/config
install -d -m 0750 -g bonanza /etc/bonanza "$conf" "$conf/keys"
fetch_params "/$STACK/worker" "$conf/keys"
fetch_params "/$STACK/public" "$conf/keys"
require_files "$conf/keys" worker-platform.key builder-execution-client.crt
for f in bonanza_worker.jsonnet bb_runner.jsonnet common.libsonnet; do
  install -m 0640 -g bonanza "$release/config/$f" "$conf/"
done
# bb_runner runs as user build, which can't read /etc/bonanza.
install -d -m 0755 /etc/bonanza-runner
install -m 0644 "$release/config/bb_runner.jsonnet" /etc/bonanza-runner/

# 3. Environment and services.
write_env /etc/bonanza/bonanza.env <<EOF
HOSTNAME=$(hostname)
INSTANCE_ID=$(imds instance-id)
NCPU=$(nproc)
CORE_IP=$(cfg coreIp)
AWS_REGION=$AWS_REGION
AWS_DEFAULT_REGION=$AWS_REGION
WORKER_ASG_NAME=$(cfg workerAsgName)
SCRATCH_DIR=$scratch/bonanza
FILEPOOL_BYTES=$filepool_bytes
LOCAL_STORE_BYTES=$local_store_bytes
BUILD_USER_ID=$(id -u build)
BUILD_GROUP_ID=$(id -g build)
BUILD_HOME=/home/build
EOF

printf 'd /run/bonanza-runner 0755 build build -\n' >/etc/tmpfiles.d/bonanza-runner.conf
systemd-tmpfiles --create /etc/tmpfiles.d/bonanza-runner.conf
install_units "$release"/host/units/worker/*
systemctl daemon-reload
systemctl stop bonanza-worker.target
systemctl start --no-block "${runners[@]}" bonanza-worker.target
log "bonanza-worker.target started from release $(basename "$release")"
