#!/usr/bin/env bash
# Claude Code development host next to the Bonanza cluster.
#
#   ./dev.sh [--stack NAME] [--cluster NAME] [--region REGION] COMMAND [ARGS]
#
# Commands:
#   deploy [--param K=V ...]   Create or update the dev host stack (needs the cluster stack).
#   up                         Start the host and wait until SSM reaches it.
#   down                       Stop the host (the /work volume stays).
#   status                     State, uptime, settings.
#   connect                    Shell as user dev in tmux session "main" (starts the host if needed).
#   admin-shell                Plain SSM shell as ssm-user, which has sudo (dev has none).
#   ssh-config [--key FILE]    Print an SSH-over-SSM config block (for VS Code Remote, git, scp);
#                              with --key, install that public key for user dev first.
#   resize GIB                 Grow the /work volume (online).
#   teardown                   Delete the stack. A snapshot of /work is kept (see README).
#
# --stack defaults to bonanza-dev, --cluster to bonanza.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib/admin.sh
. "$here/lib/admin.sh"

STACK=bonanza-dev
CLUSTER=bonanza
REGION=
while [ $# -gt 0 ]; do
  case $1 in
    --stack) STACK=$2; shift 2 ;;
    --cluster) CLUSTER=$2; shift 2 ;;
    --region) REGION=$2; shift 2 ;;
    -h|--help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
    *) break ;;
  esac
done
[ $# -ge 1 ] || die "no command (see --help)"
cmd=$1
shift
need aws jq
resolve_region
refuse_root >/dev/null || exit 1

# cluster_resource LOGICAL_ID: physical ID of a resource of the cluster stack.
cluster_resource() {
  aws cloudformation describe-stack-resource --stack-name "$CLUSTER" --logical-resource-id "$1" \
    --query StackResourceDetail.PhysicalResourceId --output text
}
cluster_output() {
  aws cloudformation describe-stacks --stack-name "$CLUSTER" \
    --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue | [0]" --output text
}
instance_id() {
  local iid
  iid=$(stack_output InstanceId 2>/dev/null) || true
  [ -n "$iid" ] && [ "$iid" != None ] || die "no dev host: run ./dev.sh deploy first"
  echo "$iid"
}
tag_of() { # INSTANCE KEY
  aws ec2 describe-instances --instance-ids "$1" \
    --query "Reservations[0].Instances[0].Tags[?Key=='$2'].Value | [0]" --output text
}

# refuse_if_killed: the cluster's kill switch keeps this host off too,
# even before its brakes Lambda (every 15 minutes) has caught up.
refuse_if_killed() {
  if [ "$(tag_of "$(cluster_output CoreInstanceId)" bonanza-killed)" = true ]; then
    die "the cluster's budget kill switch is engaged; the dev host stays off until ops.sh restore"
  fi
}

dev_up() {
  local iid state
  iid=$(instance_id)
  refuse_if_killed
  if [ "$(tag_of "$iid" bonanza-killed)" = true ]; then
    log "the cluster was restored; clearing the kill tag on the dev host"
    aws ec2 delete-tags --resources "$iid" --tags Key=bonanza-killed
  fi
  state=$(core_state "$iid")
  if [ "$state" = stopping ]; then
    aws ec2 wait instance-stopped --instance-ids "$iid"
    state=stopped
  fi
  if [ "$state" = stopped ]; then
    log "starting $iid"
    aws ec2 start-instances --instance-ids "$iid" >/dev/null
  fi
  aws ec2 wait instance-running --instance-ids "$iid"
  wait_ssm_online "$iid" 600 || die "$iid is running but SSM can't reach it yet; try again in a minute"
  log "dev host $iid is up; it stops itself when idle (./dev.sh down to stop now)"
}

case $cmd in
  deploy)
    params=()
    while [ $# -gt 0 ]; do
      case $1 in
        --param) params+=("$2"); shift 2 ;;
        *) die "unknown deploy option $1" ;;
      esac
    done
    aws cloudformation describe-stacks --stack-name "$CLUSTER" >/dev/null 2>&1 ||
      die "cluster stack $CLUSTER not found in $REGION (deploy it first, or pass --cluster)"
    given() { local kv; for kv in "${params[@]+"${params[@]}"}"; do [ "${kv%%=*}" = "$1" ] && { echo "${kv#*=}"; return 0; }; done; return 1; }
    exists=0
    if stack_exists; then
      exists=1
      status=$(aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].StackStatus' --output text)
      case $status in
        ROLLBACK_COMPLETE|ROLLBACK_FAILED)
          # A failed first deploy leaves a stack that can't be updated. It
          # holds no data (no volume survived), so delete it and start over.
          warn "stack $STACK is in $status (its first deploy failed; see its events in the CloudFormation console). Deleting it and deploying again."
          aws cloudformation delete-stack --stack-name "$STACK"
          aws cloudformation wait stack-delete-complete --stack-name "$STACK"
          exists=0 ;;
        *_IN_PROGRESS) die "stack $STACK is busy ($status); wait and retry" ;;
      esac
    fi
    itype=$(given InstanceType || { [ "$exists" = 1 ] && stack_param InstanceType; } || echo m7i.4xlarge)
    if [ "$exists" = 1 ]; then
      # These would replace the instance, and the attached /work volume
      # can't follow it; refuse, like deploy.sh does for the core host.
      for key in AmiId SubnetId RootVolumeGiB; do
        if v=$(given "$key") && [ "$v" != "$(stack_param "$key")" ]; then
          die "changing $key would replace the dev host; not supported in place (README, Development host)"
        fi
      done
      subnet=$(stack_param SubnetId)
      ami=$(stack_param AmiId)
    else
      azs=$(aws ec2 describe-instance-type-offerings --location-type availability-zone \
        --filters "Name=instance-type,Values=$itype" --query 'InstanceTypeOfferings[].Location' --output text)
      subnet=
      for logical in SubnetA SubnetB; do
        s=$(cluster_resource "$logical")
        az=$(aws ec2 describe-subnets --subnet-ids "$s" --query 'Subnets[0].AvailabilityZone' --output text)
        if grep -qw -- "$az" <<<"$azs"; then subnet=$s; break; fi
      done
      [ -n "$subnet" ] || die "$itype isn't offered in the cluster's AZs; pick another with --param InstanceType=..."
      ami=$(aws ssm get-parameter \
        --name /aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id \
        --query Parameter.Value --output text)
    fi
    vcpus=$(aws ec2 describe-instance-types --instance-types "$itype" \
      --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text)
    quota=$(aws service-quotas get-service-quota --service-code ec2 --quota-code L-1216C47A \
      --query 'Quota.Value' --output text 2>/dev/null | cut -d. -f1 || true)
    if [ -n "$quota" ] && [ "$quota" != None ] && [ "$quota" -lt $((vcpus + 8)) ]; then
      warn "On-Demand standard vCPU quota is $quota; the core host (8) and this host ($vcpus) need $((vcpus + 8)). Request more in Service Quotas, or the host won't start while the core runs."
    fi
    overrides=(
      "MainStackName=$CLUSTER" "VpcId=$(cluster_resource Vpc)" "SubnetId=$subnet"
      "CoreInstanceId=$(cluster_output CoreInstanceId)" "AlertTopicArn=$(cluster_output AlertTopicArn)"
      "ClusterBucket=$(cluster_output BucketName)" "AmiId=$ami" "InstanceType=$itype"
    )
    for kv in "${params[@]+"${params[@]}"}"; do
      case ${kv%%=*} in InstanceType|AmiId|SubnetId) ;; *) overrides+=("$kv") ;; esac
    done
    log "deploying stack $STACK ($itype) next to cluster $CLUSTER"
    aws cloudformation deploy --stack-name "$STACK" \
      --template-file "$here/cloudformation/dev-host.yaml" --capabilities CAPABILITY_IAM \
      --parameter-overrides "${overrides[@]}" --tags "bonanza-stack=$STACK" \
      --no-fail-on-empty-changeset
    iid=$(instance_id)
    if [ "$(core_state "$iid")" = running ]; then
      wait_ssm_online "$iid" 900 || die "the dev host never came online in SSM"
      log "waiting for the first-boot setup (packages, Node.js, Claude Code; about 5-10 minutes)"
      run_on "$iid" 'cloud-init status --wait >/dev/null; systemctl is-active dev-host-boot && sudo -iu dev bash -lc "claude --version && bazel --version 2>/dev/null | head -n 1; df -h /work | tail -n 1"' ||
        warn "setup not finished or failed; see README, Development host, troubleshooting"
    fi
    cat <<EOF

Dev host $iid ready. Next (README, Development host, steps 2-6):
  ./dev.sh --stack $STACK connect      # shell as dev, in tmux
  dev-setup                            # on the host: Claude Code login, GitHub, git, clones
EOF
    ;;
  up)
    dev_up
    ;;
  down)
    iid=$(instance_id)
    if [ "$(core_state "$iid")" != stopped ]; then
      aws ec2 stop-instances --instance-ids "$iid" >/dev/null
      log "stopping $iid (the /work volume keeps everything)"
      aws ec2 wait instance-stopped --instance-ids "$iid"
    fi
    log "stopped"
    ;;
  status)
    iid=$(instance_id)
    aws ec2 describe-instances --instance-ids "$iid" --output json | jq -r '
      .Reservations[0].Instances[0] as $i
      | ($i.Tags // [] | map({(.Key): .Value}) | add) as $t
      | "instance: \($i.InstanceId) \($i.InstanceType) \($i.State.Name)",
        "since:    \($i.LaunchTime)",
        "idle:     stops after \($t["bonanza-idle-minutes"] // "?") minutes idle",
        (if $t["bonanza-killed"] == "true" then "KILLED:   the cluster kill switch stopped it (dev.sh up after ops.sh restore)" else empty end)'
    vol=$(stack_output DataVolumeId)
    aws ec2 describe-volumes --volume-ids "$vol" --query 'Volumes[0].[VolumeId,Size,State]' --output text |
      { read -r v size st; echo "work:     $v ${size} GiB ($st)"; }
    ;;
  admin-shell)
    iid=$(instance_id)
    refuse_if_killed
    [ "$(core_state "$iid")" = running ] || dev_up
    exec aws ssm start-session --target "$iid"
    ;;
  connect)
    iid=$(instance_id)
    refuse_if_killed
    [ "$(core_state "$iid")" = running ] || dev_up
    exec aws ssm start-session --target "$iid" --document-name AWS-StartInteractiveCommand \
      --parameters '{"command":["sudo -iu dev tmux new-session -A -s main"]}'
    ;;
  ssh-config)
    iid=$(instance_id)
    if [ "${1:-}" = --key ]; then
      [ -f "${2:-}" ] || die "usage: dev.sh ssh-config [--key PUBLIC_KEY_FILE]"
      key=$(head -n 1 "$2")
      # Strict, because the key goes into a shell command on the host.
      [[ $key =~ ^(ssh-ed25519|ssh-rsa|ecdsa-sha2-[a-z0-9-]+|sk-[a-z0-9@.-]+)\ [A-Za-z0-9+/=]+(\ [A-Za-z0-9@._+-]*)?$ ]] ||
        die "$2 doesn't look like an SSH public key"
      [ "$(core_state "$iid")" = running ] || dev_up
      # As dev, not root: dev controls its home and could link
      # authorized_keys to a system file.
      run_on "$iid" "runuser -u dev -- sh -c 'umask 077; d=/work/home/dev/.ssh; f=\$d/authorized_keys;
        [ -L \$d ] || [ -L \$f ] && { echo refusing: symlink >&2; exit 1; };
        mkdir -p \$d && touch \$f && { grep -qxF \"$key\" \$f || echo \"$key\" >>\$f; }'" >/dev/null
      log "installed $2 for user dev" >&2
    fi
    profile=
    [ -n "${AWS_PROFILE:-}" ] && profile=" --profile $AWS_PROFILE"
    cat <<EOF
# Add to ~/.ssh/config. The host must be running (./dev.sh up); SSH goes
# through SSM, so no port is open. Needs the Session Manager plugin.
Host $STACK
  HostName $iid
  User dev
  ProxyCommand aws ssm start-session --region $REGION$profile --target %h --document-name AWS-StartSSHSession --parameters portNumber=%p
  ServerAliveInterval 60
EOF
    ;;
  resize)
    [ $# -eq 1 ] && [[ $1 =~ ^[0-9]+$ ]] || die "usage: dev.sh resize GIB"
    "$0" --stack "$STACK" --cluster "$CLUSTER" --region "$REGION" deploy --param "DataVolumeGiB=$1"
    iid=$(instance_id)
    vol=$(stack_output DataVolumeId)
    until [ "$(aws ec2 describe-volumes-modifications --volume-ids "$vol" \
        --query 'VolumesModifications[0].ModificationState' --output text)" != modifying ]; do sleep 10; done
    if [ "$(core_state "$iid")" = running ]; then
      # shellcheck disable=SC2016 # expanded on the host
      run_on "$iid" 'resize2fs "$(findmnt -no SOURCE /work)" && df -h /work'
    else
      log "/work grows at the next start"
    fi
    ;;
  teardown)
    vol=$(stack_output DataVolumeId 2>/dev/null || true)
    [ "$vol" != None ] || vol=
    echo "This deletes stack $STACK and the dev host. CloudFormation snapshots"
    echo "the /work volume (${vol:-none}) first; the snapshot stays until you delete it."
    read -r -p "Type the stack name to continue: " answer
    [ "$answer" = "$STACK" ] || die "aborted"
    # Stopped first, so that detaching /work can't hang on a mounted file
    # system. A failed first deploy may have no instance at all.
    iid=$(stack_output InstanceId 2>/dev/null || true)
    if [ -n "$iid" ] && [ "$iid" != None ] && [ "$(core_state "$iid" 2>/dev/null)" = running ]; then
      aws ec2 stop-instances --instance-ids "$iid" >/dev/null
      aws ec2 wait instance-stopped --instance-ids "$iid"
    fi
    aws cloudformation delete-stack --stack-name "$STACK"
    lookup="aws ec2 describe-snapshots --region $REGION --owner-ids self --filters Name=volume-id,Values=${vol:-<volume>} --query 'Snapshots[].[SnapshotId,State,StartTime]' --output text"
    log "deleting; snapshotting /work can take a while. To find the snapshot later:"
    echo "  $lookup"
    # Our own wait: the CLI waiter gives up after an hour, and a large
    # snapshot can take longer.
    while :; do
      st=$(aws cloudformation describe-stacks --stack-name "$STACK" \
        --query 'Stacks[0].StackStatus' --output text 2>/dev/null) || break   # gone
      case $st in
        DELETE_IN_PROGRESS) sleep 30 ;;
        DELETE_COMPLETE) break ;;
        *) die "stack deletion ended in $st; see its events in the CloudFormation console" ;;
      esac
    done
    snaps=
    [ -z "$vol" ] || snaps=$(aws ec2 describe-snapshots --owner-ids self --filters "Name=volume-id,Values=$vol" \
      --query 'Snapshots[].SnapshotId' --output text)
    log "stack deleted. Snapshot(s) of /work: ${snaps:-none}"
    [ -z "$snaps" ] || echo "Delete them when you no longer need the data: aws ec2 delete-snapshot --snapshot-id <id>"
    ;;
  *) die "unknown command $cmd (see --help)" ;;
esac
