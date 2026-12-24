#!/bin/bash
# Functions shared by setup-core.sh and setup-worker.sh. Sourced, not run.
# shellcheck shell=bash

log() { echo "bonanza-setup: $*" >&2; }
die() { log "ERROR: $*"; exit 1; }

# imds PATH: read instance metadata with IMDSv2 (the launch template and
# the core instance require tokens).
imds() {
  local token
  token=$(curl -sSf -X PUT http://169.254.169.254/latest/api/token \
    -H 'X-aws-ec2-metadata-token-ttl-seconds: 300')
  curl -sSf -H "X-aws-ec2-metadata-token: $token" \
    "http://169.254.169.254/latest/meta-data/$1"
}

# stack_config: print the stack configuration JSON that CloudFormation
# keeps in /<stack>/config/stack. Cached, so that a later boot still
# works if SSM is briefly unreachable.
stack_config() {
  local cache=/etc/bonanza/stack.json value
  if value=$(aws ssm get-parameter --name "/$STACK/config/stack" \
      --query Parameter.Value --output text 2>/dev/null) &&
     jq -e . >/dev/null <<<"$value"; then
    printf '%s\n' "$value" >"$cache.new" && mv "$cache.new" "$cache"
  elif [ -s "$cache" ]; then
    log "WARNING: using cached stack configuration"
  else
    die "cannot read /$STACK/config/stack"
  fi
  cat "$cache"
}

# fetch_params PATH DIR: write every parameter under PATH into DIR, one
# file per parameter, named after the last path component. Files are
# readable by root and the bonanza group only.
fetch_params() {
  local path=$1 dir=$2 json name value
  json=$(aws ssm get-parameters-by-path --path "$path" --with-decryption \
    --output json) || die "cannot read parameters under $path"
  while IFS= read -r name; do
    value=$(jq -r --arg n "$name" '.Parameters[] | select(.Name == $n) | .Value' <<<"$json")
    ( umask 027; printf '%s\n' "$value" >"$dir/.${name##*/}.new" )
    chgrp bonanza "$dir/.${name##*/}.new"
    mv "$dir/.${name##*/}.new" "$dir/${name##*/}"
  done < <(jq -r '.Parameters[].Name' <<<"$json")
}

# require_files DIR FILE...: fail unless every key file exists.
require_files() {
  local dir=$1 f
  shift
  for f in "$@"; do
    [ -s "$dir/$f" ] || die "missing $dir/$f (did deploy.sh create the SSM parameters?)"
  done
}

# setup_scratch: format and mount instance-store NVMe at /mnt/nvme.
# Instance store is empty after every stop, so it is formatted whenever
# it isn't mounted. Several devices are striped with mdadm (RAID 0).
# Prints the scratch directory: /mnt/nvme, or /var/lib/bonanza/scratch
# on the root volume if the instance type has no instance store.
setup_scratch() {
  local devs=() target
  if mountpoint -q /mnt/nvme; then
    echo /mnt/nvme
    return
  fi
  mapfile -t devs < <(lsblk -dn -o NAME,MODEL |
    awk '/Amazon EC2 NVMe Instance Storage/ { print "/dev/" $1 }' | sort -u)
  if [ "${#devs[@]}" -eq 0 ]; then
    log "no instance-store NVMe; using the root volume for scratch space"
    mkdir -p /var/lib/bonanza/scratch
    echo /var/lib/bonanza/scratch
    return
  fi
  if [ "${#devs[@]}" -eq 1 ]; then
    target=${devs[0]}
  else
    target=/dev/md/bonanza-scratch
    if [ ! -e "$target" ]; then
      mdadm --create "$target" --run --level=0 --raid-devices="${#devs[@]}" "${devs[@]}" >&2
    fi
  fi
  log "formatting instance store $target (${devs[*]})"
  mkfs.ext4 -q -F -E nodiscard -m 0 -L bonanza-scratch "$target" >&2
  mkdir -p /mnt/nvme
  mount -o noatime "$target" /mnt/nvme
  echo /mnt/nvme
}

# ensure_layout DIR SHARDS_PER_REPLICA VOLUME_BYTES: make DIR/layout.env
# describe the shard layout for SHARDS_PER_REPLICA shards per replica.
# Keeps an existing layout with the same shard count. Otherwise calls
# stop_shards (defined by the caller) and removes DIR/shard_* before
# writing the new layout, because shards must never reopen block files
# with a different geometry. 85% of the volume, minus 5 GiB for
# Prometheus, goes to the shards; each also has three 1% hash maps.
ensure_layout() {
  local dir=$1 spr=$2 volume=$3 layout=$1/layout.env old blob
  if [ -f "$layout" ]; then
    old=$(sed -n 's/^LAYOUT_SHARDS_PER_REPLICA=//p' "$layout")
    [ "$old" = "$spr" ] && return 0
    log "shard count changed from ${old:-?} to $spr"
    rm -f "$layout"
  fi
  if compgen -G "$dir/shard_*" >/dev/null; then
    log "new shard layout: stopping the shards and wiping their data (the cache)"
    stop_shards
    rm -rf "$dir"/shard_*
  fi
  blob=$(( (volume * 85 / 100 - 5 * 1024 * 1024 * 1024) * 100 / (2 * spr * 103) ))
  [ "$blob" -gt 1000000000 ] || die "data volume too small for $spr shard(s) per replica"
  printf 'LAYOUT_SHARDS_PER_REPLICA=%s\nSHARD_BLOB_BYTES=%s\n' "$spr" "$blob" >"$layout.new"
  mv "$layout.new" "$layout"
}

# restrict_build_user CORE_IP: build actions run as user "build" in the
# host's network namespace. Keep them away from instance metadata (the
# worker role's credentials, which can read the worker platform key)
# and from the scheduler's worker port on the core host. Idempotent;
# setup-worker.sh runs it at every boot.
restrict_build_user() {
  local core_ip=$1 rule
  for rule in "-d 169.254.169.254" "-d $core_ip -p tcp --dport 8982"; do
    # shellcheck disable=SC2086 # rule is a list of arguments
    iptables -C OUTPUT -m owner --uid-owner build $rule -j REJECT 2>/dev/null ||
      iptables -I OUTPUT -m owner --uid-owner build $rule -j REJECT
  done
  # The IPv6 metadata endpoint is off (no IPv6 in this VPC); block it
  # anyway, but don't fail where the kernel has no IPv6 tables.
  ip6tables -C OUTPUT -m owner --uid-owner build -d fd00:ec2::254 -j REJECT 2>/dev/null ||
    ip6tables -I OUTPUT -m owner --uid-owner build -d fd00:ec2::254 -j REJECT 2>/dev/null ||
    log "ip6tables unavailable; IPv6 metadata endpoint not blocked"
}

# fs_bytes DIR: size of the file system holding DIR, in bytes.
fs_bytes() { df -B1 --output=size "$1" | tail -n 1 | tr -d ' '; }

# install_units SRC...: copy systemd units from the release.
install_units() {
  local u
  for u in "$@"; do
    install -m 0644 "$u" /etc/systemd/system/
  done
}

# write_env FILE: write KEY=VALUE lines from stdin atomically, mode 0640.
write_env() {
  ( umask 027; cat >"$1.new" )
  chgrp bonanza "$1.new"
  mv "$1.new" "$1"
}
