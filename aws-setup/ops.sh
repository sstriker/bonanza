#!/usr/bin/env bash
# Day-2 operations for the Bonanza cluster, from an admin workstation.
#
#   ./ops.sh [--stack NAME] [--region REGION] COMMAND [ARGS]
#
# Commands:
#   status             Stack, core host, workers, release, kill switch, budget.
#   health             Run host/health.sh on the core host (starts nothing).
#   start              Start the core host (refused while the kill switch is engaged).
#   stop               Stop the core host the way the idle watchdog does.
#   publish DIR        Publish a release built by release/build-release.sh.
#   roll-core          Make the running core host install releases/current now.
#   roll-workers       Terminate running workers; new ones use releases/current.
#   resize-data GIB    Grow the data volume (online). Add --relayout to use the
#                      new space for the shards (empties the cache).
#   relayout           Fit the shards to the data volume (empties the cache).
#   rotate-keys        Generate new keys, roll the core host, replace workers.
#   kill-test          Fire the budget kill switch for real, to test it.
#   restore            Undo the kill switch: untag the core host, workers back to MaxSize.
#   cloud-user         Create the IAM user for Claude Code cloud sessions, or
#                      print what to do next if it exists.
#   cloud-user-delete  Delete that user and its access keys.
#   teardown           Delete everything: stack, bucket contents, keys.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib/admin.sh
. "$here/lib/admin.sh"

STACK=bonanza
REGION=
while [ $# -gt 0 ]; do
  case $1 in
    --stack) STACK=$2; shift 2 ;;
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
stack_exists || die "stack $STACK does not exist in $REGION"
bucket=$(stack_output BucketName)
core=$(stack_output CoreInstanceId)
asg=$(stack_output WorkerAutoScalingGroup)

killed() {
  [ "$(aws ec2 describe-instances --instance-ids "$core" \
    --query "Reservations[0].Instances[0].Tags[?Key=='bonanza-killed'].Value | [0]" --output text)" = true ]
}

# The idle watchdog (core user data) with --now: workers to 0, services
# stopped in order, then power off.
graceful_stop='/usr/local/sbin/bonanza-idle-watchdog --now'

# stop_core: stop the services in order (as the idle watchdog does),
# then the instance. Falls back to a plain stop if that fails.
stop_core() {
  [ "$(core_state "$core")" = running ] || return 0
  run_on "$core" "$graceful_stop" || warn "graceful stop failed; stopping the instance"
  sleep 20
  [ "$(core_state "$core")" = running ] && aws ec2 stop-instances --instance-ids "$core" >/dev/null
  aws ec2 wait instance-stopped --instance-ids "$core"
}

cloud_stack=$STACK-cloud-user

cloud_user_exists() {
  aws cloudformation describe-stacks --stack-name "$cloud_stack" >/dev/null 2>&1
}

# The access keys were made by hand, and IAM refuses to delete a user
# that still has any.
delete_cloud_user() {
  local user=$STACK-cloud keys k
  # No user left means no keys either: a retry after a partial delete.
  if aws iam get-user --user-name "$user" >/dev/null 2>&1; then
    keys=$(aws iam list-access-keys --user-name "$user" --query 'AccessKeyMetadata[].AccessKeyId' --output text)
    for k in $keys; do
      aws iam delete-access-key --user-name "$user" --access-key-id "$k"
    done
  fi
  aws cloudformation delete-stack --stack-name "$cloud_stack"
  aws cloudformation wait stack-delete-complete --stack-name "$cloud_stack"
  log "deleted $user and its access keys; also delete the network secret at claude.ai/code"
}

case $cmd in
  cloud-user)
    policy=$(stack_output ClientAccessPolicyArn)
    aws cloudformation deploy --stack-name "$cloud_stack" \
      --template-file "$here/cloudformation/cloud-user.yaml" \
      --parameter-overrides "ClusterStack=$STACK" "ClientAccessPolicyArn=$policy" \
      --capabilities CAPABILITY_NAMED_IAM --no-fail-on-empty-changeset
    cat <<EOF

IAM user $STACK-cloud can use the cluster and nothing else. By hand:
1. IAM console > Users > $STACK-cloud > Security credentials > Create access
   key ("Application running outside AWS"). Keep that page open.
2. claude.ai/code > your environment > Network secrets > Add secret.
   Secret type: AWS SigV4. Paste both values there, never in a chat.
   Allowed websites:
     ssm.$REGION.amazonaws.com
     ec2.$REGION.amazonaws.com
     $bucket.s3.$REGION.amazonaws.com
   Leave out ssmmessages.$REGION.amazonaws.com: it carries the tunnel's
   WebSocket, which needs no signature and fails if the proxy signs it.
   (The IAM console suggests Roles Anywhere instead. That needs a private
   key inside the sessions; this secret stays outside them.)
3. Same environment > Setup script: paste the output of
     client/make-cloud-setup.sh --stack $STACK --region $REGION
4. In a new cloud session: bonanza-connect --check
EOF
    ;;
  cloud-user-delete)
    cloud_user_exists || die "there is no stack $cloud_stack"
    delete_cloud_user
    ;;
  status)
    echo "stack:    $STACK ($(aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].StackStatus' --output text))"
    echo "core:     $core $(core_state "$core")$(killed && echo ' KILLED (ops.sh restore)')"
    aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$asg" \
      --query 'AutoScalingGroups[0].[MinSize,MaxSize,DesiredCapacity,length(Instances)]' --output text |
      { read -r min max desired n; echo "workers:  $asg min=$min max=$max desired=$desired instances=$n"; }
    echo "release:  $(aws s3 cp "s3://$bucket/releases/current" - 2>/dev/null || echo none)"
    aws budgets describe-budget --account-id "$(aws sts get-caller-identity --query Account --output text)" \
      --budget-name "$STACK-monthly" \
      --query 'Budget.[CalculatedSpend.ActualSpend.Amount,BudgetLimit.Amount]' --output text 2>/dev/null |
      { read -r spent limit; echo "budget:   $spent of $limit USD this month"; } || true
    ;;
  health)
    [ "$(core_state "$core")" = running ] || die "the core host is not running (ops.sh start)"
    run_on "$core" /opt/bonanza/current/host/health.sh
    ;;
  start)
    killed && die "the kill switch is engaged; find out why, then run ops.sh restore"
    aws ec2 start-instances --instance-ids "$core" >/dev/null
    aws ec2 wait instance-running --instance-ids "$core"
    wait_ssm_online "$core" 900 || die "the core host did not come online in SSM"
    log "core host running; services start within a few minutes (ops.sh health)"
    ;;
  stop)
    stop_core
    log "core host stopped"
    ;;
  publish)
    [ $# -eq 1 ] || die "usage: ops.sh publish DIR"
    "$here/release/publish-release.sh" "$1" "$bucket"
    log "running hosts pick it up at their next start (or: ops.sh roll-core, ops.sh roll-workers)"
    ;;
  roll-core)
    run_on "$core" 'systemctl restart bonanza-bootstrap.service && sleep 60 && /opt/bonanza/current/host/health.sh'
    ;;
  roll-workers)
    for i in $(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$asg" \
        --query 'AutoScalingGroups[0].Instances[].InstanceId' --output text); do
      aws autoscaling terminate-instance-in-auto-scaling-group --instance-id "$i" \
        --no-should-decrement-desired-capacity >/dev/null
      log "terminating worker $i"
    done
    ;;
  resize-data)
    [ $# -ge 1 ] || die "usage: ops.sh resize-data GIB [--relayout]"
    vol=$(stack_output DataVolumeId)
    # Through the stack (DataVolumeGiB), so that CloudFormation and the
    # volume agree; CloudFormation modifies the volume in place.
    log "Growing $vol to $1 GiB through the stack"
    "$here/deploy.sh" --stack "$STACK" --region "$REGION" --yes --no-wait --param "DataVolumeGiB=$1"
    until [ "$(aws ec2 describe-volumes-modifications --volume-ids "$vol" \
        --query 'VolumesModifications[0].ModificationState' --output text)" != modifying ]; do sleep 10; done
    if [ "$(core_state "$core")" = running ]; then
      if [ "${2:-}" = --relayout ]; then
        run_on "$core" 'rm -f /srv/bonanza/layout.env && systemctl restart bonanza-bootstrap.service'
      else
        # shellcheck disable=SC2016 # expanded on the core host
        run_on "$core" 'resize2fs "$(findmnt -no SOURCE /srv/bonanza)"'
      fi
    else
      log "the file system grows at the next start${2:+; then run this again with --relayout}"
    fi
    ;;
  relayout)
    [ "$(core_state "$core")" = running ] || die "the core host is not running (ops.sh start)"
    echo "This empties the cache and interrupts running builds."
    read -r -p "Type the stack name to continue: " answer
    [ "$answer" = "$STACK" ] || die "aborted"
    run_on "$core" 'rm -f /srv/bonanza/layout.env && systemctl restart bonanza-bootstrap.service && sleep 60 && /opt/bonanza/current/host/health.sh && cat /srv/bonanza/layout.env'
    ;;
  rotate-keys)
    log "Generating new keys under /$STACK/. Clients must run bonanza-up again."
    log "A new encryption seed makes every client miss the cache once."
    generate_keys 1 || die "key generation failed"
    if [ "$(core_state "$core")" = running ]; then
      run_on "$core" 'systemctl restart bonanza-bootstrap.service'
    fi
    "$0" --stack "$STACK" --region "$REGION" roll-workers
    ;;
  kill-test)
    topic=$(stack_output BudgetTopicArn)
    echo "This fires the budget kill switch: workers to max 0, core host stopped and tagged."
    read -r -p "Type the stack name to continue: " answer
    [ "$answer" = "$STACK" ] || die "aborted"
    aws sns publish --topic-arn "$topic" --subject "kill switch test" \
      --message '{"test": "ops.sh kill-test"}' >/dev/null
    for _ in $(seq 30); do
      sleep 10
      max=$(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$asg" \
        --query 'AutoScalingGroups[0].MaxSize' --output text)
      if [ "$max" = 0 ] && killed; then
        log "kill switch worked: worker MaxSize 0, core host $(core_state "$core") and tagged bonanza-killed"
        log "undo with: ./ops.sh --stack $STACK restore"
        exit 0
      fi
    done
    die "kill switch did not act within 5 minutes; see CloudWatch Logs /aws/lambda/$STACK-kill-switch"
    ;;
  restore)
    # AWS Budgets notifies once per threshold per month. Restoring while
    # spend is still at or over the limit would leave the SNS path
    # disarmed (the Lambda's own 4-hourly check would kill again).
    budget=$(aws budgets describe-budget \
      --account-id "$(aws sts get-caller-identity --query Account --output text)" \
      --budget-name "$STACK-monthly" --query Budget --output json) ||
      die "can't read budget $STACK-monthly, so can't tell whether spend is under it; not restoring"
    limit=$(jq -r '.BudgetLimit.Amount // empty' <<<"$budget")
    spent=$(jq -r '.CalculatedSpend.ActualSpend.Amount // empty' <<<"$budget")
    [[ $limit =~ ^[0-9]+(\.[0-9]+)?$ ]] || die "budget $STACK-monthly has no readable limit ($limit); not restoring"
    if [ -z "$spent" ]; then
      warn "the budget has no actual spend yet (new budget); counting it as 0"
      spent=0
    fi
    [[ $spent =~ ^[0-9]+(\.[0-9]+)?$ ]] || die "unreadable actual spend ($spent); not restoring"
    if awk -v s="$spent" -v l="$limit" 'BEGIN { exit !(s >= l) }'; then
      die "actual spend $spent USD is at or over the budget of $limit USD. Raise it first
(./deploy.sh --stack $STACK --budget N, with N above $spent), then run restore again."
    fi
    max=$(stack_param WorkerMaxSize)
    aws ec2 delete-tags --resources "$core" --tags Key=bonanza-killed
    aws autoscaling update-auto-scaling-group --auto-scaling-group-name "$asg" --max-size "$max"
    log "kill switch reset: core host untagged, worker MaxSize $max. Start with ops.sh start or bonanza-up."
    ;;
  teardown)
    echo "This deletes stack $STACK, the data volume (the cache), every release in"
    echo "s3://$bucket and the keys under /$STACK/ in SSM. It can't be undone."
    read -r -p "Type the stack name to continue: " answer
    [ "$answer" = "$STACK" ] || die "aborted"
    # A development host (dev.sh) uses this stack's VPC; it must go first.
    devs=$(aws ec2 describe-instances --filters "Name=tag:bonanza-cluster,Values=$STACK" \
      "Name=instance-state-name,Values=pending,running,stopping,stopped" \
      --query 'Reservations[].Instances[].InstanceId' --output text)
    [ -z "$devs" ] || die "a development host ($devs) uses this cluster's VPC: run ./dev.sh teardown first"
    # Its user has this stack's client policy attached, which blocks deletion.
    if cloud_user_exists; then delete_cloud_user; fi
    aws cloudformation update-termination-protection --stack-name "$STACK" \
      --no-enable-termination-protection >/dev/null
    aws autoscaling update-auto-scaling-group --auto-scaling-group-name "$asg" \
      --min-size 0 --max-size 0 --desired-capacity 0 || true
    # Stopped first, so that detaching the data volume can't hang on a
    # mounted file system.
    stop_core
    # The bucket policy denies deletes under the cache prefixes to anyone
    # but the core role (Phase 1); drop it so the bucket can be emptied.
    aws s3api delete-bucket-policy --bucket "$bucket"
    log "emptying s3://$bucket"
    aws s3 rm "s3://$bucket" --recursive --only-show-errors
    log "deleting the stack (5-10 minutes)"
    aws cloudformation delete-stack --stack-name "$STACK"
    aws cloudformation wait stack-delete-complete --stack-name "$STACK"
    log "deleting the keys under /$STACK/"
    for p in "${KEY_PARAMS[@]}"; do
      aws ssm delete-parameter --name "/$STACK/$p" 2>/dev/null || true
    done
    left=$(aws ssm get-parameters-by-path --path "/$STACK" --recursive --query 'Parameters[].Name' --output text)
    [ -z "$left" ] || warn "parameters left under /$STACK: $left"
    log "teardown complete. The GitHub repository variables and any OIDC provider created outside the stack remain."
    ;;
  *) die "unknown command $cmd (see --help)" ;;
esac
