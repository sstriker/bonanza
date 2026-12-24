#!/usr/bin/env bash
# Functions shared by deploy.sh and ops.sh. Sourced, not run.
# shellcheck shell=bash

log() { printf '==> %s\n' "$*" >&2; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

need() {
  local t
  for t in "$@"; do
    command -v "$t" >/dev/null 2>&1 || die "$t is not installed (see README.md, Prerequisites)"
  done
}

# Region: --region, else AWS_REGION, else the CLI profile's region.
resolve_region() {
  if [ -z "${REGION:-}" ]; then
    REGION=${AWS_REGION:-${AWS_DEFAULT_REGION:-$(aws configure get region 2>/dev/null || true)}}
  fi
  [ -n "$REGION" ] || die "no region: pass --region or set AWS_REGION"
  export AWS_REGION=$REGION AWS_DEFAULT_REGION=$REGION
}

# refuse_root: stop if the credentials are the account's root user.
# Root should only do the few root-only tasks (README.md, Step 0).
refuse_root() {
  local arn
  arn=$(aws sts get-caller-identity --query Arn --output text) ||
    die "no AWS credentials (aws sts get-caller-identity failed). See README.md, Step 0; with IAM Identity Center run: aws sso login"
  case $arn in
    arn:*:iam::*:root)
      die "these are the account's root credentials ($arn). Don't use root for this.
Create an admin identity first (README.md, Step 0: IAM Identity Center and
'aws configure sso'), delete any root access keys, and run again with
AWS_PROFILE set to that profile." ;;
  esac
  echo "$arn"
}

stack_exists() {
  aws cloudformation describe-stacks --stack-name "$STACK" >/dev/null 2>&1
}

# stack_output KEY: one output of the stack.
stack_output() {
  aws cloudformation describe-stacks --stack-name "$STACK" \
    --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue | [0]" --output text
}

# stack_param KEY: one parameter value of the stack.
stack_param() {
  aws cloudformation describe-stacks --stack-name "$STACK" \
    --query "Stacks[0].Parameters[?ParameterKey=='$1'].ParameterValue | [0]" --output text
}

core_state() {
  aws ec2 describe-instances --instance-ids "$1" \
    --query 'Reservations[0].Instances[0].State.Name' --output text
}

# wait_ssm_online INSTANCE_ID TIMEOUT_SECONDS
wait_ssm_online() {
  local iid=$1 deadline=$(( $(date +%s) + $2 )) ping
  while :; do
    ping=$(aws ssm describe-instance-information \
      --filters "Key=InstanceIds,Values=$iid" \
      --query 'InstanceInformationList[0].PingStatus' --output text 2>/dev/null || true)
    [ "$ping" = Online ] && return 0
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    sleep 10
  done
}

# run_on INSTANCE_ID COMMAND: run a shell command on the instance with
# SSM Run Command, print its output, and return its exit status.
run_on() {
  local iid=$1 cmd=$2 id status
  id=$(aws ssm send-command --instance-ids "$iid" --document-name AWS-RunShellScript \
    --comment "bonanza ops" \
    --parameters "$(jq -cn --arg c "$cmd" '{commands: [$c], executionTimeout: ["3600"]}')" \
    --query Command.CommandId --output text) || return 1
  while :; do
    sleep 5
    status=$(aws ssm get-command-invocation --command-id "$id" --instance-id "$iid" \
      --query Status --output text 2>/dev/null || echo Pending)
    case $status in Pending|InProgress|Delayed) continue ;; esac
    break
  done
  aws ssm get-command-invocation --command-id "$id" --instance-id "$iid" \
    --query '[StandardOutputContent, StandardErrorContent]' --output text
  [ "$status" = Success ]
}

# Keys. Same types as deployments/demo: X25519 for platform keys,
# Ed25519 for certificates and tag signing, 32 random bytes for the AES
# key and the client encryption seed.
KEY_PARAMS=(
  core/builder-platform.key core/fetcher-platform.key
  core/builder-execution-client.key core/cache-tag-signing.key
  core/stats-tag-signing.key core/stats-encryption.key
  worker/worker-platform.key
  client/client.key client/encryption-seed
  public/builder-platform.pub public/fetcher-platform.pub public/worker-platform.pub
  public/builder-execution-client.crt public/client.crt
)

check_openssl() {
  local d
  d=$(mktemp -d)
  if ! openssl genpkey -algorithm X25519 -out "$d/k" >/dev/null 2>&1 ||
     ! openssl genpkey -algorithm ED25519 -out "$d/k" >/dev/null 2>&1; then
    rm -rf "$d"
    die "openssl cannot generate X25519/Ed25519 keys; install OpenSSL 1.1.1 or newer (LibreSSL lacks them)"
  fi
  rm -rf "$d"
}

# existing_key_params: number of key parameters of this stack in SSM.
existing_key_params() {
  local p n=0
  for p in "${KEY_PARAMS[@]}"; do
    if aws ssm get-parameter --name "/$STACK/$p" --query Parameter.Name --output text >/dev/null 2>&1; then
      n=$((n + 1))
    fi
  done
  echo "$n"
}

# make_keys DIR: generate every key file into DIR (one file per entry of
# KEY_PARAMS, named after its last path component).
make_keys() (
  set -e
  cd "$1"
  umask 077
  for k in builder-platform fetcher-platform worker-platform; do
    openssl genpkey -algorithm X25519 -out "$k.key"
    openssl pkey -in "$k.key" -pubout -outform DER | openssl base64 -A >"$k.pub"
  done
  for k in builder-execution-client client; do
    openssl genpkey -algorithm ED25519 -out "$k.key"
    openssl req -new -x509 -key "$k.key" -subj / -days 3650 -out "$k.crt" 2>/dev/null
  done
  openssl genpkey -algorithm ED25519 -out cache-tag-signing.key
  openssl genpkey -algorithm ED25519 -out stats-tag-signing.key
  openssl rand -base64 32 >stats-encryption.key
  openssl rand -base64 32 >encryption-seed
)

# generate_keys OVERWRITE: create every key and store it in SSM.
# Private material is a SecureString (encrypted with the account's
# aws/ssm key); public keys and certificates are plain Strings. The
# files only exist in a private temporary directory, removed on exit.
generate_keys() (
  overwrite=$1
  d=$(mktemp -d)
  trap 'rm -rf "$d"' EXIT
  chmod 700 "$d"
  make_keys "$d" || die "key generation failed"
  for p in "${KEY_PARAMS[@]}"; do
    case $p in public/*) type=String ;; *) type=SecureString ;; esac
    args=(--name "/$STACK/$p" --type "$type" --value "file://$d/${p#*/}")
    if [ "$overwrite" = 1 ]; then
      args+=(--overwrite)
    else
      args+=(--tags "Key=bonanza-stack,Value=$STACK")
    fi
    aws ssm put-parameter "${args[@]}" >/dev/null || die "cannot store /$STACK/$p"
  done
)
