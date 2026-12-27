#!/bin/bash
# Per-boot setup of the core host. bonanza-bootstrap (from the stack's
# cloud-init user data) runs this from the current release after every
# boot, and again whenever an operator rolls a new release onto the core
# (deploy/ops.sh roll-core). Safe to run any number of times.
#
# 1. Mount instance-store NVMe at /mnt/nvme (scratch, wiped at stop).
# 2. Mount the EBS data volume at /srv/bonanza, formatting it only if it
#    has no file system or partition table at all.
# 3. Fetch keys from SSM Parameter Store into /etc/bonanza/config/keys.
# 4. Render /etc/bonanza/bonanza.env and Prometheus' configuration.
# 5. Install the systemd units and (re)start bonanza.target.
set -euo pipefail
# shellcheck source=/dev/null
. /etc/bonanza/bootstrap.env
export AWS_REGION AWS_DEFAULT_REGION="$AWS_REGION" PATH="$PATH:/snap/bin"
release=$(readlink -f /opt/bonanza/current)
# shellcheck source=lib.sh
. "$release/host/lib.sh"

config=$(stack_config)
cfg() { jq -er --arg k "$1" '.[$k]' <<<"$config"; }
data_volume_id=$(cfg dataVolumeId)
shards_per_replica=$(cfg shardsPerReplica)

id bonanza >/dev/null 2>&1 ||
  useradd --system --home-dir /var/lib/bonanza --shell /usr/sbin/nologin bonanza
install -d -m 0755 /var/lib/bonanza

# 1. Scratch space.
scratch=$(setup_scratch)
install -d -o bonanza -g bonanza -m 0750 "$scratch/bonanza"
# Builders, each running one build at a time; more builds queue up. One
# peaked at 8 GB of memory and 3 cores on 2026-12-24. Three at their peak
# are a tight fit on an r6id.xlarge (4 vCPUs, 32 GiB), but never coincided:
# the host averaged 3% CPU on 25 and 26 December 2026 with 8 vCPUs.
builders=3
# File pools: a quarter of instance store each, at most 50 GB. On the
# root volume (no instance store), 10% each.
if [ "$scratch" = /mnt/nvme ]; then
  pool_bytes=$(( $(fs_bytes "$scratch") / 4 ))
else
  pool_bytes=$(( $(fs_bytes "$scratch") / 10 ))
fi
[ "$pool_bytes" -le 50000000000 ] || pool_bytes=50000000000
# The builders and the fetcher must fit in scratch space together.
builder_pool_bytes=$(( $(fs_bytes "$scratch") / 2 / builders ))
[ "$builder_pool_bytes" -le "$pool_bytes" ] || builder_pool_bytes=$pool_bytes

# 2. Data volume. The attachment can lag behind the first boot.
dev=
for _ in $(seq 120); do
  for d in "/dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_${data_volume_id//-/}" /dev/xvdf /dev/sdf; do
    if [ -b "$d" ]; then dev=$(readlink -f "$d"); break 2; fi
  done
  sleep 5
done
[ -n "$dev" ] || die "data volume $data_volume_id is not attached"
if ! mountpoint -q /srv/bonanza; then
  rc=0
  blkid -p "$dev" >/dev/null 2>&1 || rc=$?
  case $rc in
    0) ;;
    2) log "data volume $dev is blank: formatting it (first boot)"
       mkfs.ext4 -q -L bonanza-data -m 0 "$dev" ;;
    *) die "blkid failed on $dev (exit $rc); refusing to format" ;;
  esac
  install -d /srv/bonanza
  mount -o noatime "$dev" /srv/bonanza
fi
# Pick up a volume that was grown (ops.sh resize-data). Online and safe.
resize2fs "$dev" >/dev/null 2>&1 || true

# The shard layout (blob size per shard) is fixed when first computed,
# so that block device files never change size under a shard. A new
# layout (no layout.env: first boot, or ops.sh relayout;
# or a different ShardsPerReplica) wipes the old shard files first.
stop_shards() { systemctl stop bonanza.target 'bonanza-shard@*.service' || true; }
ensure_layout /srv/bonanza "$shards_per_replica" "$(fs_bytes /srv/bonanza)"
# shellcheck source=/dev/null
. /srv/bonanza/layout.env
shards=()
# Replica A only. Files of a replica B from releases before the single
# replica stay on the volume until the next relayout, so that rolling
# back is possible.
for i in $(seq 0 $((shards_per_replica - 1))); do
  shards+=("a$i")
  install -d -o bonanza -g bonanza -m 0750 "/srv/bonanza/shard_a$i" "/srv/bonanza/shard_a$i/persistent_state"
done
install -d -o bonanza -g bonanza -m 0750 /srv/bonanza/prometheus

# 3. Keys and configuration files.
conf=/etc/bonanza/config
install -d -m 0750 -g bonanza /etc/bonanza "$conf" "$conf/keys"
fetch_params "/$STACK/core" "$conf/keys"
fetch_params "/$STACK/public" "$conf/keys"
require_files "$conf/keys" \
  builder-platform.key fetcher-platform.key builder-execution-client.key \
  builder-execution-client.crt client.crt cache-tag-signing.key \
  stats-tag-signing.key stats-encryption.key worker-platform.pub
for f in "$release"/config/*.jsonnet "$release"/config/*.libsonnet; do
  install -m 0640 -g bonanza "$f" "$conf/"
done

# 4. Environment for all services.
write_env /etc/bonanza/bonanza.env <<EOF
HOSTNAME=$(hostname)
NCPU=$(nproc)
AWS_REGION=$AWS_REGION
WORKER_ASG_NAME=$(cfg workerAsgName)
WORKERS_PER_INSTANCE=$(cfg workersPerInstance)
WORKER_PLATFORM_PUBLIC_KEY=$(tr -d '[:space:]' <"$conf/keys/worker-platform.pub")
SHARDS_PER_REPLICA=$shards_per_replica
SHARD_BLOB_BYTES=$SHARD_BLOB_BYTES
SCRATCH_DIR=$scratch/bonanza
BUILDER_FILEPOOL_BYTES=$builder_pool_bytes
FETCHER_FILEPOOL_BYTES=$pool_bytes
EOF

{
  echo "global: { scrape_interval: 15s, evaluation_interval: 15s }"
  echo "rule_files: [prometheus-rules.yml]"
  echo "scrape_configs:"
  echo "  - job_name: bonanza"
  echo "    static_configs:"
  for i in $(seq 0 $((builders - 1))); do
    echo "      - targets: ['127.0.0.1:$((9970 + i))']"
    echo "        labels: { service: builder, builder: '$i' }"
  done
  echo "      - targets: ['127.0.0.1:9981']"
  echo "        labels: { service: frontend }"
  echo "      - targets: ['127.0.0.1:9984']"
  echo "        labels: { service: fetcher }"
  echo "      - targets: ['127.0.0.1:9985']"
  echo "        labels: { service: scheduler }"
  echo "      - targets: ['127.0.0.1:9986']"
  echo "        labels: { service: browser }"
  for s in "${shards[@]}"; do
    echo "      - targets: ['127.0.0.1:$((9990 + ${s:1}))']"
    echo "        labels: { service: shard, shard: $s }"
  done
  # Workers come and go. Job "worker" is bonanza_worker,
  # "worker-node" the machine as a whole, including build actions.
  asg=$(cfg workerAsgName)
  for job in worker:9983 worker-node:9984; do
    echo "  - job_name: ${job%:*}"
    echo "    ec2_sd_configs:"
    echo "      - region: $AWS_REGION"
    echo "        port: ${job#*:}"
    echo "        refresh_interval: 15s"
    echo "        filters:"
    echo "          - { name: 'tag:aws:autoscaling:groupName', values: ['$asg'] }"
    echo "          - { name: instance-state-name, values: [running] }"
    echo "    relabel_configs:"
    echo "      - { source_labels: [__meta_ec2_instance_id], target_label: instance }"
    echo "      - { target_label: service, replacement: ${job%:*} }"
  done
  echo "  - job_name: core-node"
  echo "    static_configs:"
  echo "      - targets: ['127.0.0.1:9987']"
  echo "        labels: { service: core-node }"
  echo "  - job_name: prometheus"
  echo "    static_configs:"
  echo "      - targets: ['127.0.0.1:9090']"
} >/etc/bonanza/prometheus.yml
install -m 0644 "$release/config/prometheus-rules.yml" /etc/bonanza/prometheus-rules.yml

# 5. systemd units.
printf 'd /run/bonanza 0750 bonanza bonanza -\n' >/etc/tmpfiles.d/bonanza.conf
systemd-tmpfiles --create /etc/tmpfiles.d/bonanza.conf
# Releases before 2026-12-25 had a single, unnumbered builder. Stop it
# while systemd still knows its unit.
if [ -e /etc/systemd/system/bonanza-builder.service ]; then
  systemctl stop bonanza-builder.service
  rm -f /etc/systemd/system/bonanza-builder.service
fi
install_units "$release"/host/units/core/*
install -d /etc/systemd/system/bonanza.target.d /etc/systemd/system/bonanza-frontend.service.d
{
  echo "# Generated by setup-core.sh"
  echo "[Unit]"
  for s in "${shards[@]}"; do echo "Wants=bonanza-shard@$s.service"; done
  for i in $(seq 0 $((builders - 1))); do echo "Wants=bonanza-builder@$i.service"; done
} >/etc/systemd/system/bonanza.target.d/10-shards.conf
{
  echo "# Generated by setup-core.sh: start after, and stop before, the shards."
  echo "[Unit]"
  for s in "${shards[@]}"; do echo "After=bonanza-shard@$s.service"; done
} >/etc/systemd/system/bonanza-frontend.service.d/10-shards.conf
systemctl daemon-reload

# Restart everything, so that a rolled release takes effect. Stopping
# the target stops builder, fetcher and browser first, then the
# scheduler, frontend and shards (reverse start order).
systemctl stop bonanza.target 'bonanza-shard@*.service'
systemctl start --no-block bonanza.target
log "bonanza.target started from release $(basename "$release")"
