#!/usr/bin/env bash
# Deploy (or update) the Bonanza Phase 0 cluster from an admin workstation.
#
#   ./deploy.sh --alert-email <budget-email> [options]
#
# Steps, all idempotent (re-run it to update the stack):
#   1. Preflight: tools, credentials, region, quotas, AZs, existing OIDC
#      provider and anomaly monitor.
#   2. Keys: generate them once and store them in SSM Parameter Store.
#   3. CloudFormation: create or update the stack, wait for it, and turn
#      on termination protection.
#   4. Release: publish one (--release DIR or --build-release CHECKOUT),
#      or check that s3://<bucket>/releases/current exists.
#   5. Health: start the core host if needed and run host/health.sh on it.
#   6. Print what is left to do by hand and how to connect.
#
# Options:
#   --alert-email ADDR        Budget, anomaly and alarm emails (required on create).
#   --stack NAME              Stack name and SSM prefix (default: bonanza).
#   --region REGION           AWS region (default: AWS_REGION or the CLI profile).
#   --github-repo OWNER/REPO  Create the GitHub OIDC roles for this repository.
#   --budget USD              Monthly budget for the kill switch (default 150).
#   --worker-max N            Worker ASG MaxSize (default 6).
#   --release DIR             Publish a release built by release/build-release.sh.
#   --build-release CHECKOUT  Build a release from a Bonanza checkout with Bazel, then publish it.
#   --no-wait                 Don't start the core host or wait for health.
#   --param KEY=VALUE         Any other stack parameter (repeatable).
#   --yes                     Don't ask for confirmation.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib/admin.sh
. "$here/lib/admin.sh"

STACK=bonanza
REGION=
ALERT_EMAIL=
GITHUB_REPO=
BUDGET=
WORKER_MAX=
RELEASE_DIR=
BUILD_CHECKOUT=
WAIT=1
YES=0
EXTRA=()
while [ $# -gt 0 ]; do
  case $1 in
    --alert-email) ALERT_EMAIL=$2; shift 2 ;;
    --stack) STACK=$2; shift 2 ;;
    --region) REGION=$2; shift 2 ;;
    --github-repo) GITHUB_REPO=$2; shift 2 ;;
    --budget) BUDGET=$2; shift 2 ;;
    --worker-max) WORKER_MAX=$2; shift 2 ;;
    --release) RELEASE_DIR=$2; shift 2 ;;
    --build-release) BUILD_CHECKOUT=$2; shift 2 ;;
    --no-wait) WAIT=0; shift ;;
    --param) EXTRA+=("$2"); shift 2 ;;
    --yes) YES=1; shift ;;
    -h|--help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
    *) die "unknown option $1 (see --help)" ;;
  esac
done
[[ $STACK =~ ^[a-z][a-z0-9-]{1,30}$ ]] || die "--stack must be lowercase letters, digits and dashes"

# ---------------------------------------------------------------- 1.
log "Preflight"
need aws jq openssl curl
grep -q '^aws-cli/2\.' <<<"$(aws --version 2>&1)" || die "AWS CLI v2 is required"
check_openssl
resolve_region
caller=$(refuse_root) || exit 1
account=$(cut -d: -f5 <<<"$caller")
log "account $account as $caller, region $REGION, stack $STACK"

exists=0
if stack_exists; then
  exists=1
  status=$(aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].StackStatus' --output text)
  case $status in
    ROLLBACK_COMPLETE|ROLLBACK_FAILED|DELETE_FAILED)
      die "stack $STACK is in $status (a failed create). Look at its events, delete it with
  aws cloudformation delete-stack --stack-name $STACK
and run deploy.sh again. The keys in SSM are kept and reused." ;;
    *_IN_PROGRESS) die "stack $STACK is busy ($status); wait and retry" ;;
  esac
fi
if [ "$exists" = 0 ] && [ -z "$ALERT_EMAIL" ]; then
  die "--alert-email is required when creating the stack"
fi

param_or_default() { # KEY DEFAULT: value from --param, the stack, or DEFAULT
  local kv
  for kv in "${EXTRA[@]+"${EXTRA[@]}"}"; do
    [ "${kv%%=*}" = "$1" ] && { echo "${kv#*=}"; return; }
  done
  if [ "$exists" = 1 ]; then stack_param "$1"; else echo "$2"; fi
}
core_type=$(param_or_default CoreInstanceType r6id.2xlarge)
worker_types=(
  "$(param_or_default WorkerInstanceType1 c6id.4xlarge)"
  "$(param_or_default WorkerInstanceType2 m6id.4xlarge)"
  "$(param_or_default WorkerInstanceType3 c5d.4xlarge)"
)
worker_vcpus=$(param_or_default WorkerVcpus 16)
worker_max=${WORKER_MAX:-$(param_or_default WorkerMaxSize 6)}

# All worker types must have WorkerVcpus vCPUs, or bb_autoscaler's
# workers-per-instance arithmetic is wrong.
for t in "${worker_types[@]}"; do
  v=$(aws ec2 describe-instance-types --instance-types "$t" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>/dev/null) ||
    die "instance type $t does not exist in $REGION"
  [ "$v" = "$worker_vcpus" ] || die "worker type $t has $v vCPUs, WorkerVcpus is $worker_vcpus"
done
core_vcpus=$(aws ec2 describe-instance-types --instance-types "$core_type" \
  --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text)

# Quotas (vCPUs). The Spot quota is brake 1: AWS refuses anything beyond it.
quota() {
  aws service-quotas get-service-quota --service-code ec2 --quota-code "$1" \
    --query 'Quota.Value' --output text 2>/dev/null | cut -d. -f1
}
spot_quota=$(quota L-34B43A08 || true)
od_quota=$(quota L-1216C47A || true)
want_spot=$(( worker_max * worker_vcpus ))
if [ -z "$spot_quota" ] || [ "$spot_quota" = None ]; then
  warn "could not read the Spot vCPU quota (L-34B43A08)"
elif [ "$spot_quota" -lt "$worker_vcpus" ]; then
  warn "Spot vCPU quota is $spot_quota: no worker can launch. Request $want_spot in Service Quotas (manual step)."
elif [ "$spot_quota" -lt "$want_spot" ]; then
  warn "Spot vCPU quota $spot_quota allows only $(( spot_quota / worker_vcpus )) of $worker_max workers. Request $want_spot."
elif [ "$spot_quota" -gt "$want_spot" ]; then
  log "Spot vCPU quota is $spot_quota, above the $want_spot the workers need; the quota brake is looser than the ASG."
fi
if [ -n "$od_quota" ] && [ "$od_quota" != None ] && [ "$od_quota" -lt "$core_vcpus" ]; then
  warn "On-Demand standard vCPU quota is $od_quota; the core host ($core_type) needs $core_vcpus."
fi

# Availability zones: keep the stack's on update (changing them would
# replace the network and the core host); otherwise pick the first AZ
# that offers the core type and a worker type, and a second one that
# offers a worker type.
offered() {
  aws ec2 describe-instance-type-offerings --location-type availability-zone \
    --filters "Name=instance-type,Values=$1" --query 'InstanceTypeOfferings[].Location' --output text |
    tr '\t' '\n' | sort
}
if [ "$exists" = 1 ]; then
  az_a=$(stack_param AvailabilityZoneA)
  az_b=$(stack_param AvailabilityZoneB)
else
  core_azs=$(offered "$core_type")
  worker_azs=$( { for t in "${worker_types[@]}"; do offered "$t"; done; } | sort -u)
  az_a=$(comm -12 <(echo "$core_azs") <(echo "$worker_azs") | head -n 1)
  [ -n "$az_a" ] || die "no AZ in $REGION offers both $core_type and one of the worker types (${worker_types[*]})"
  az_b=$( { echo "$worker_azs" | grep -vxF "$az_a" || true; } | head -n 1)
  [ -n "$az_b" ] || die "only $az_a offers the worker types (${worker_types[*]}); workers need a second AZ. Pick other types with --param WorkerInstanceType1..3"
fi
log "availability zones: $az_a (core, workers), $az_b (workers)"

# Changing these replaces the core host (or the whole network). With a
# fixed private IP and an attached data volume, CloudFormation can't
# create the replacement next to the old host, so refuse (README.md,
# Day-2, "Things the stack can't change in place").
if [ "$exists" = 1 ]; then
  for key in CoreAmiId CoreRootVolumeGiB CorePrivateIp AvailabilityZoneA AvailabilityZoneB VpcCidr SubnetACidr SubnetBCidr; do
    for kv in "${EXTRA[@]+"${EXTRA[@]}"}"; do
      if [ "${kv%%=*}" = "$key" ] && [ "${kv#*=}" != "$(stack_param "$key")" ]; then
        die "changing $key would replace the core host, which this stack can't do in place (README.md, Day-2)"
      fi
    done
  done
fi

# The core AMI is pinned: a new AMI would replace the core host.
if [ "$exists" = 1 ]; then
  core_ami=$(stack_param CoreAmiId)
else
  core_ami=$(aws ssm get-parameter \
    --name /aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id \
    --query Parameter.Value --output text)
fi

# GitHub OIDC: an account can only have one provider per URL.
oidc_arn=
github_repo=${GITHUB_REPO:-$( [ "$exists" = 1 ] && stack_param GitHubRepository || true)}
[ "$github_repo" = None ] && github_repo=
if [ -n "$github_repo" ]; then
  owns_provider=0
  if [ "$exists" = 1 ] && aws cloudformation describe-stack-resource --stack-name "$STACK" \
      --logical-resource-id GitHubOidcProvider >/dev/null 2>&1; then
    owns_provider=1
  fi
  if [ "$owns_provider" = 0 ]; then
    oidc_arn=$(aws iam list-open-id-connect-providers --query 'OpenIDConnectProviderList[].Arn' --output text |
      tr '\t' '\n' | grep '/token.actions.githubusercontent.com$' || true)
    [ -n "$oidc_arn" ] && log "using the existing GitHub OIDC provider $oidc_arn"
  fi
fi

# Cost Anomaly Detection: an account can only have one AWS services monitor.
anomaly=true
if ! { [ "$exists" = 1 ] && aws cloudformation describe-stack-resource --stack-name "$STACK" \
        --logical-resource-id AnomalyMonitor >/dev/null 2>&1; }; then
  if ! n=$(aws ce get-anomaly-monitors --region us-east-1 \
      --query "length(AnomalyMonitors[?MonitorType=='DIMENSIONAL' && MonitorDimension=='SERVICE'])" \
      --output text 2>/dev/null); then
    # A failing check usually means Cost Explorer isn't enabled yet (new
    # account, README.md step 0.4). Creating the monitor would then fail
    # and roll back the whole stack.
    anomaly=false
    warn "can't query Cost Anomaly Detection (Cost Explorer not enabled yet?); not creating the anomaly monitor. Rerun deploy.sh in a day to add it."
  elif [ "$n" != 0 ]; then
    anomaly=false
    log "an AWS services anomaly monitor exists already; not creating another"
  fi
fi

# Kill switch engaged? Then keep it engaged: a stack update that touches
# the worker group can reset its MaxSize, and the core host stays off.
killed=0
if [ "$exists" = 1 ]; then
  core_id=$(stack_output CoreInstanceId)
  if [ "$(aws ec2 describe-instances --instance-ids "$core_id" \
      --query "Reservations[0].Instances[0].Tags[?Key=='bonanza-killed'].Value | [0]" --output text)" = true ]; then
    killed=1
    warn "the budget kill switch is engaged: updating the stack, but workers stay at 0 and the core host stays stopped (ops.sh restore)"
  fi
fi

if [ "$YES" = 0 ]; then
  echo
  echo "About to deploy stack '$STACK' in account $account, region $REGION."
  echo "Idle cost is about 15 USD/month (data volume, root volume); see README.md, Costs."
  read -r -p "Continue? [y/N] " answer
  [ "$answer" = y ] || [ "$answer" = Y ] || die "aborted"
fi

# ---------------------------------------------------------------- 2.
n=$(existing_key_params)
if [ "$n" = 0 ]; then
  log "Generating keys into SSM Parameter Store under /$STACK/"
  generate_keys 0 || die "key generation failed"
elif [ "$n" != "${#KEY_PARAMS[@]}" ]; then
  die "only $n of ${#KEY_PARAMS[@]} key parameters exist under /$STACK; run ./ops.sh rotate-keys to regenerate all"
else
  log "Keys exist under /$STACK/ (rotate with ./ops.sh rotate-keys)"
fi

# ---------------------------------------------------------------- 3.
log "Deploying CloudFormation stack $STACK (this takes 5-10 minutes on create)"
overrides=(
  "AvailabilityZoneA=$az_a" "AvailabilityZoneB=$az_b" "CoreAmiId=$core_ami"
  "GitHubRepository=$github_repo" "GitHubOidcProviderArn=$oidc_arn"
  "CreateAnomalyMonitor=$anomaly" "WorkerMaxSize=$worker_max"
)
[ -n "$ALERT_EMAIL" ] && overrides+=("AlertEmail=$ALERT_EMAIL")
[ -n "$BUDGET" ] && overrides+=("MonthlyBudgetUsd=$BUDGET")
overrides+=("${EXTRA[@]+"${EXTRA[@]}"}")
aws cloudformation deploy \
  --stack-name "$STACK" \
  --template-file "$here/cloudformation/bonanza.yaml" \
  --capabilities CAPABILITY_IAM \
  --parameter-overrides "${overrides[@]}" \
  --tags "bonanza-stack=$STACK" \
  --no-fail-on-empty-changeset
aws cloudformation update-termination-protection --stack-name "$STACK" \
  --enable-termination-protection >/dev/null
bucket=$(stack_output BucketName)
core=$(stack_output CoreInstanceId)
if [ "$killed" = 1 ]; then
  aws autoscaling update-auto-scaling-group --auto-scaling-group-name "$(stack_output WorkerAutoScalingGroup)" \
    --min-size 0 --max-size 0 --desired-capacity 0
  WAIT=0
fi
log "stack ready: bucket $bucket, core host $core"

# ---------------------------------------------------------------- 4.
if [ -n "$BUILD_CHECKOUT" ]; then
  RELEASE_DIR=$(mktemp -d)
  log "Building a release from $BUILD_CHECKOUT into $RELEASE_DIR"
  "$here/release/build-release.sh" "$BUILD_CHECKOUT" "$RELEASE_DIR"
fi
if [ -n "$RELEASE_DIR" ]; then
  log "Publishing the release in $RELEASE_DIR"
  "$here/release/publish-release.sh" "$RELEASE_DIR" "$bucket"
fi
current=$(aws s3 cp "s3://$bucket/releases/current" - 2>/dev/null | tr -d '[:space:]' || true)
if [ -z "$current" ]; then
  cat >&2 <<EOF

No release yet: s3://$bucket/releases/current does not exist. The core
host waits for one (and stops itself after IdleMinutes). Publish one:
  - from GitHub: run the "bonanza-release" workflow (README.md, step 4), or
  - from here: ./deploy.sh --stack $STACK --release DIR | --build-release CHECKOUT
Then run ./ops.sh --stack $STACK health.
EOF
  WAIT=0
else
  log "current release: $current"
fi

# ---------------------------------------------------------------- 5.
if [ "$WAIT" = 1 ]; then
  state=$(core_state "$core")
  if [ "$state" = stopping ]; then
    aws ec2 wait instance-stopped --instance-ids "$core"
    state=stopped
  fi
  if [ "$state" = stopped ]; then
    log "Starting the core host"
    aws ec2 start-instances --instance-ids "$core" >/dev/null
  fi
  aws ec2 wait instance-running --instance-ids "$core"
  log "Waiting for the SSM agent on the core host"
  wait_ssm_online "$core" 900 || die "the core host never came online in SSM (see README.md, Troubleshooting)"
  log "Waiting for the core services (first boot installs packages and formats the data volume)"
  deadline=$(( $(date +%s) + 1800 ))
  until out=$(run_on "$core" "test -x /opt/bonanza/current/host/health.sh && /opt/bonanza/current/host/health.sh" 2>&1); do
    [ "$(date +%s)" -lt "$deadline" ] || { echo "$out" >&2; die "core services not healthy after 30 minutes"; }
    sleep 30
  done
  echo "$out"
fi

# ---------------------------------------------------------------- 6.
cat <<EOF

Done. Stack '$STACK' in $REGION.

Manual steps (AWS can't do these for you):
  - Confirm the SNS subscription email sent to the alert address, or
    alarm emails won't arrive. Budget emails need no confirmation.
  - Spot vCPU quota: Service Quotas > EC2 > "All Standard (A, C, D, H, I,
    M, R, T, Z) Spot Instance Requests" = $want_spot (current: ${spot_quota:-unknown}).
EOF
if [ -n "$github_repo" ]; then
  cat <<EOF
  - GitHub repository variables for $github_repo (Settings > Secrets and
    variables > Actions > Variables):
      BONANZA_AWS_REGION       = $REGION
      BONANZA_STACK            = $STACK
      BONANZA_BUCKET           = $bucket
      BONANZA_CI_ROLE_ARN      = $(stack_output CiRoleArn)
      BONANZA_RELEASE_ROLE_ARN = $(stack_output ReleaseRoleArn)
    Create the environments first (README.md, step 4): "$(param_or_default GitHubEnvironment bonanza)"
    with required reviewers, "$(param_or_default GitHubReleaseEnvironment bonanza-release)" limited to main.
  - The OIDC subject format the roles trust (needs repository admin rights):
      gh api -X PUT repos/$github_repo/actions/oidc/customization/sub \\
        -F use_default=false -f 'include_claim_keys[]=repo' \\
        -f 'include_claim_keys[]=context' -f 'include_claim_keys[]=ref'
EOF
fi
cat <<EOF
  - Developers: attach $(stack_output ClientAccessPolicyArn)
    to their IAM user or SSO permission set.

Connect:  ./client/bonanza-up --stack $STACK --region $REGION
Status:   ./ops.sh --stack $STACK status
EOF
