#!/usr/bin/env bash
# Offline regression tests with a stubbed AWS CLI (no AWS account).
#
#   tools/test-offline.sh
#
# Covers: the per-boot bootstrap (one and several releases, bad
# checksum), release retention, root refusal, the shard layout wipe, the
# build-user firewall, ops.sh restore's budget guard, deploy.sh's
# kill-switch, replacement and Cost Explorer guards, bonanza-up's tunnel
# shutdown, and the cost-brake Lambda. Needs bash, python3 with PyYAML,
# openssl, jq, tar, and sha256sum.
set -uo pipefail
export PYTHONDONTWRITEBYTECODE=1
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
T=$(mktemp -d)
trap 'pkill -f "sleep 4242" 2>/dev/null; rm -rf "$T"' EXIT
pass=0
fail=0
ok() { pass=$((pass + 1)); echo "PASS $*"; }
bad() { fail=$((fail + 1)); echo "FAIL $*"; }
check() { local name=$1; shift; if "$@"; then ok "$name"; else bad "$name"; fi; }
check_not() { local name=$1; shift; if "$@"; then bad "$name"; else ok "$name"; fi; }

# The stub AWS CLI: logs every call to $STUB_LOG and answers from
# $STUB_DIR/<words joined by _> files or the cases below.
mkdir -p "$T/bin"
cat >"$T/bin/aws" <<'EOF'
#!/usr/bin/env bash
echo "aws $*" >>"$STUB_LOG"
case "$*" in
  --version) echo "aws-cli/2.31.0" ;;
  "sts get-caller-identity --query Arn --output text") echo "${STUB_ARN:-arn:aws:sts::123456789012:assumed-role/AWSReservedSSO_AdministratorAccess_x/admin}" ;;
  "sts get-caller-identity --query Account --output text") echo 123456789012 ;;
  "configure get region") echo eu-west-1 ;;
  "ssm get-parameter --name /bonanza/config/stack"*) cat "$STUB_DIR/config" ;;
  "s3 cp s3://bucket/releases/current -") cat "$STUB_DIR/current" 2>/dev/null || exit 1 ;;
  "s3 cp --only-show-errors s3://bucket/releases/"*) src=${4#s3://bucket/releases/}; cp "$STUB_DIR/releases/$src" "$5" ;;
  "s3 cp --only-show-errors - "*) cat >/dev/null ;;
  "s3 cp --only-show-errors "*|"s3 rm "*) ;;
  "s3api list-objects-v2"*) cat "$STUB_DIR/listing" ;;
  "budgets describe-budget"*) [ -n "${STUB_BUDGET_FAIL:-}" ] && exit 254; cat "$STUB_DIR/budget.json" ;;
  "cloudformation describe-stacks --stack-name bonanza") echo ok ;;
  "cloudformation describe-stacks --stack-name bonanza --query Stacks[0].StackStatus --output text") echo UPDATE_COMPLETE ;;
  "cloudformation describe-stacks --stack-name bonanza --query Stacks[0].Outputs"*)
    key=$(sed -n "s/.*OutputKey=='\([A-Za-z]*\)'.*/\1/p" <<<"$*"); cat "$STUB_DIR/out-$key" 2>/dev/null || echo "x-$key" ;;
  "cloudformation describe-stacks --stack-name bonanza --query Stacks[0].Parameters"*)
    key=$(sed -n "s/.*ParameterKey=='\([A-Za-z0-9]*\)'.*/\1/p" <<<"$*"); cat "$STUB_DIR/param-$key" 2>/dev/null || echo "p-$key" ;;
  "cloudformation describe-stack-resource"*) exit 1 ;;
  "ec2 describe-instances --instance-ids"*) cat "$STUB_DIR/killed" 2>/dev/null || echo None ;;
  "ec2 describe-instance-types"*) echo 16 ;;
  "service-quotas get-service-quota"*) echo 96.0 ;;
  "ce get-anomaly-monitors"*) [ -n "${STUB_CE_FAIL:-}" ] && exit 255; echo 0 ;;
  "iam list-open-id-connect-providers"*) echo "" ;;
  "ssm get-parameter --name /bonanza/"*) exit 1 ;;
  "ssm get-parameter --name /aws/service/"*) echo ami-0123456789abcdef0 ;;
  "ssm put-parameter"*|"cloudformation deploy"*|"cloudformation update-termination-protection"*) ;;
  "autoscaling set-instance-protection"*|"autoscaling update-auto-scaling-group"*|"ec2 delete-tags"*|"ssm terminate-session"*) ;;
  "ssm start-session"*)
    # Like the plugin: a child process that keeps the session open.
    port=$(sed -n 's/.*portNumber=\([0-9]*\),.*/\1/p' <<<"$*")
    # Role session names are often email addresses (dots, @).
    echo "Starting session with SessionId: dev.name@example.com-0a1b2cxyz$port."
    sleep 4242 &
    echo $! >"$STUB_DIR/plugin-$port.pid"
    wait ;;
  *) echo "stub: unexpected: aws $*" >&2; exit 99 ;;
esac
EOF
chmod +x "$T/bin/aws"
export PATH="$T/bin:$PATH" STUB_LOG="$T/aws.log" STUB_DIR="$T/stub"
mkdir -p "$STUB_DIR/releases"

# ------------------------------------------------------------------
# 0. The worker's bootcmd runs before sysinit.target; a systemd-run with
# default dependencies waits for that target and hangs the boot.
boot=$(grep -- '--unit=bonanza-max-lifetime' "$root/cloudformation/bonanza.yaml")
if grep -q -- '--timer-property=DefaultDependencies=no' <<<"$boot" &&
   grep -q -- ' --property=DefaultDependencies=no' <<<"$boot"
then ok "worker lifetime timer doesn't deadlock the boot"; else bad "worker lifetime timer deadlocks the boot"; fi

# 1. Bootstrap from the template, with paths moved under $T.
mkdir -p "$T/ud"
python3 "$here/render_userdata.py" "$root/cloudformation/bonanza.yaml" "$T/ud" >/dev/null
boot=$T/bootstrap
sed -e "s#/etc/bonanza#$T/etc/bonanza#g" -e "s#/opt/bonanza#$T/opt/bonanza#g" \
  "$T/ud/core/usr/local/sbin/bonanza-bootstrap" >"$boot"
mkdir -p "$T/etc/bonanza"
printf 'ROLE=core\nSTACK=bonanza\nAWS_REGION=eu-west-1\nBUCKET=bucket\nRELEASE_WAIT_SECONDS=0\n' >"$T/etc/bonanza/bootstrap.env"
make_release() { # NAME: a release whose setup-core.sh records that it ran
  local d=$T/rel-$1
  mkdir -p "$d/host" "$STUB_DIR/releases/$1"
  printf '#!/bin/sh\necho "%s" >"%s/ran"\n' "$1" "$T" >"$d/host/setup-core.sh"
  chmod +x "$d/host/setup-core.sh"
  tar -czf "$STUB_DIR/releases/$1/bonanza.tar.gz" -C "$d" .
  (cd "$STUB_DIR/releases/$1" && sha256sum bonanza.tar.gz >bonanza.tar.gz.sha256)
}
make_release r1
echo r1 >"$STUB_DIR/current"
rm -f "$T/ran"
bash "$boot" 2>/dev/null
check "bootstrap with one release runs setup (C1)" [ "$(cat "$T/ran" 2>/dev/null)" = r1 ]
for n in r2 r3 r4 r5; do make_release "$n"; echo "$n" >"$STUB_DIR/current"; bash "$boot" 2>/dev/null; sleep 1; done
echo r2 >"$STUB_DIR/current"  # roll back to an older one
rm -f "$T/ran"
bash "$boot" 2>/dev/null
kept=$(find "$T/opt/bonanza/releases" -mindepth 1 -maxdepth 1 ! -name '.*' -exec basename {} \; | sort | tr '\n' ' ')
check "bootstrap with several releases runs setup" [ "$(cat "$T/ran" 2>/dev/null)" = r2 ]
check "bootstrap keeps current + 2 newest others ($kept)" [ "$kept" = "r2 r4 r5 " ]
check "current points at r2" [ "$(basename "$(readlink -f "$T/opt/bonanza/current")")" = r2 ]
make_release r6
echo "0000000000000000000000000000000000000000000000000000000000000000  bonanza.tar.gz" >"$STUB_DIR/releases/r6/bonanza.tar.gz.sha256"
echo r6 >"$STUB_DIR/current"
rm -f "$T/ran"
bash "$boot" 2>/dev/null
check "bootstrap refuses a bad checksum" test ! -e "$T/ran" -a ! -d "$T/opt/bonanza/releases/r6"

# ------------------------------------------------------------------
# 2. Release retention.
pub=$T/pub
mkdir -p "$pub"
echo r9 >"$pub/NAME"
echo x >"$pub/bonanza.tar.gz"
(cd "$pub" && sha256sum bonanza.tar.gz >bonanza.tar.gz.sha256)
echo y >"$pub/bonanza_bazel-linux-amd64"
for i in 1 2 3 4 5 6 7 8; do printf '2026-12-0%sT00:00:00+00:00\treleases/r%s/bonanza.tar.gz\n' "$i" "$i"; done >"$STUB_DIR/listing"
# r9, the one just published, is the oldest: it must be kept anyway.
printf '2026-11-01T00:00:00+00:00\treleases/r9/bonanza.tar.gz\n' >>"$STUB_DIR/listing"
: >"$STUB_LOG"
"$root/release/publish-release.sh" "$pub" bucket 5 >/dev/null
deleted=$(sed -n 's#.*s3 rm --only-show-errors --recursive s3://bucket/releases/\([^/]*\)/#\1#p' "$STUB_LOG" | sort | tr '\n' ' ')
check "publish keeps the 5 newest + current, deletes [$deleted]" [ "$deleted" = "r1 r2 r3 " ]
check "publish writes releases/current last" [ "$(grep -n 's3 cp' "$STUB_LOG" | tail -n 1 | grep -c 'releases/current')" = 1 ]

# ------------------------------------------------------------------
# 3. Root refusal.
for arn in arn:aws:iam::123456789012:root arn:aws-us-gov:iam::123456789012:root; do
  out=$(STUB_ARN=$arn "$root/deploy.sh" --alert-email a@example.com --yes 2>&1)
  check "deploy.sh refuses $arn" grep -q 'root credentials' <<<"$out"
  out=$(STUB_ARN=$arn "$root/ops.sh" status 2>&1)
  check "ops.sh refuses $arn" grep -q 'root credentials' <<<"$out"
done

# ------------------------------------------------------------------
# 4. Shard layout (M6) and the build-user firewall (M4).
if (
  # shellcheck source=../host/lib.sh
  . "$root/host/lib.sh"
  d=$T/srv
  mkdir -p "$d/shard_a0" "$d/shard_b0"
  echo old >"$d/shard_a0/location_blob_map"
  stopped=0
  stop_shards() { stopped=$((stopped + 1)); }
  ensure_layout "$d" 1 150000000000 2>/dev/null
  [ "$stopped" = 1 ] && [ ! -e "$d/shard_a0" ] && [ ! -e "$d/shard_b0" ] || exit 1
  # One replica gets all of the shards' space: (127.5 GB - 5 GiB) / 1.03.
  grep -q '^SHARD_BLOB_BYTES=118574' "$d/layout.env" || exit 4
  grep -q '^LAYOUT_SHARDS_PER_REPLICA=1$' "$d/layout.env" || exit 1
  mkdir -p "$d/shard_a0" && echo keep >"$d/shard_a0/x"
  ensure_layout "$d" 1 150000000000 2>/dev/null
  [ "$stopped" = 1 ] && [ -e "$d/shard_a0/x" ] || exit 2
  # The layout of a two-replica release is kept as it is.
  printf 'LAYOUT_SHARDS_PER_REPLICA=1\nSHARD_BLOB_BYTES=62000000000\n' >"$d/layout.env"
  ensure_layout "$d" 1 150000000000 2>/dev/null
  [ -e "$d/shard_a0/x" ] && grep -q '^SHARD_BLOB_BYTES=62000000000$' "$d/layout.env" || exit 5
  ensure_layout "$d" 2 150000000000 2>/dev/null
  [ "$stopped" = 2 ] && [ ! -e "$d/shard_a0" ] && grep -q '^LAYOUT_SHARDS_PER_REPLICA=2$' "$d/layout.env" || exit 3
); then ok "layout: missing layout.env wipes old shards; same count keeps them; new count wipes (M6)"; else bad "layout (exit $?)"; fi
if (
  for t in iptables ip6tables; do
    cat >"$T/bin/$t" <<EOF
#!/usr/bin/env bash
# Emulates -C/-I against a rules file.
f="$T/$t.rules"; touch "\$f"
op=\$1; shift
rule="\$*"
case \$op in
  -C) grep -qxF -- "\$rule" "\$f" ;;
  -I) echo "\$rule" >>"\$f" ;;
esac
EOF
    chmod +x "$T/bin/$t"
  done
  # shellcheck source=../host/lib.sh
  . "$root/host/lib.sh"
  restrict_build_user 10.42.1.10 && restrict_build_user 10.42.1.10
  [ "$(wc -l <"$T/iptables.rules")" = 2 ] &&
    grep -qxF -- 'OUTPUT -m owner --uid-owner build -d 169.254.169.254 -j REJECT' "$T/iptables.rules" &&
    grep -qxF -- 'OUTPUT -m owner --uid-owner build -d 10.42.1.10 -p tcp --dport 8982 -j REJECT' "$T/iptables.rules" &&
    [ "$(wc -l <"$T/ip6tables.rules")" = 1 ] || exit 1
  printf '#!/bin/sh\nexit 3\n' >"$T/bin/ip6tables"
  restrict_build_user 10.42.1.10 2>/dev/null
); then ok "build-user firewall: IMDS and :8982 rejected, idempotent, survives no ip6tables (M4)"; else bad "build-user firewall"; fi
rm -f "$T/bin/iptables" "$T/bin/ip6tables"

# ------------------------------------------------------------------
# 5. ops.sh restore refuses while spend >= limit (H2).
echo "x-bucket" >"$STUB_DIR/out-BucketName"
budget_json() { # SPENT, or empty for a new budget without CalculatedSpend
  local spend=
  [ -n "$1" ] && spend=',"CalculatedSpend":{"ActualSpend":{"Amount":"'$1'","Unit":"USD"}}'
  printf '{"BudgetLimit":{"Amount":"150.0","Unit":"USD"}%s}\n' "$spend" >"$STUB_DIR/budget.json"
}
budget_json 160.5
: >"$STUB_LOG"
out=$("$root/ops.sh" restore 2>&1)
check "restore refuses at 160.5 of 150 USD (H2)" grep -q 'at or over the budget' <<<"$out"
check_not "restore changed nothing" grep -q 'delete-tags\|update-auto-scaling-group' "$STUB_LOG"
: >"$STUB_LOG"
out=$(STUB_BUDGET_FAIL=1 "$root/ops.sh" restore 2>&1)
check "restore refuses when the budget can't be read (N1)" grep -q "can't read budget" <<<"$out"
check_not "... and changed nothing" grep -q 'delete-tags\|update-auto-scaling-group' "$STUB_LOG"
budget_json ""
: >"$STUB_LOG"
out=$("$root/ops.sh" restore 2>&1)
check "restore treats a new budget without spend as 0, with a warning (N1)" grep -q 'counting it as 0' <<<"$out"
check "... and restores" grep -q 'ec2 delete-tags' "$STUB_LOG"
budget_json 12.0
: >"$STUB_LOG"
"$root/ops.sh" restore >/dev/null 2>&1
check "restore proceeds at 12 of 150 USD" grep -q 'ec2 delete-tags' "$STUB_LOG"

# ------------------------------------------------------------------
# 6. deploy.sh guards (L7, L9, L13).
for k in CoreInstanceType WorkerInstanceType1 WorkerInstanceType2 WorkerInstanceType3; do echo c6id.4xlarge >"$STUB_DIR/param-$k"; done
echo 16 >"$STUB_DIR/param-WorkerVcpus"; echo 6 >"$STUB_DIR/param-WorkerMaxSize"
echo eu-west-1a >"$STUB_DIR/param-AvailabilityZoneA"; echo eu-west-1b >"$STUB_DIR/param-AvailabilityZoneB"
echo ami-0aaaaaaaaaaaaaaaa >"$STUB_DIR/param-CoreAmiId"; echo None >"$STUB_DIR/param-GitHubRepository"
out=$("$root/deploy.sh" --yes --param CoreAmiId=ami-0bbbbbbbbbbbbbbbb 2>&1)
check "deploy.sh refuses a core-replacing change (L7)" grep -q 'would replace the core host' <<<"$out"
# ssm get-parameter for keys: make all 14 exist.
sed -i 's#^  "ssm get-parameter --name /bonanza/"\*) exit 1 ;;#  "ssm get-parameter --name /bonanza/"*) echo exists ;;#' "$T/bin/aws"
echo true >"$STUB_DIR/killed"
: >"$STUB_LOG"
out=$(STUB_CE_FAIL=1 "$root/deploy.sh" --yes 2>&1)
check "deploy.sh: CE check failure -> no anomaly monitor (L13)" grep -q 'CreateAnomalyMonitor=false' "$STUB_LOG"
check "deploy.sh: kill switch kept engaged after update (L9)" grep -q 'autoscaling update-auto-scaling-group --auto-scaling-group-name x-WorkerAutoScalingGroup --min-size 0 --max-size 0 --desired-capacity 0' "$STUB_LOG"
check_not "deploy.sh: doesn't start a killed core (L9)" grep -q 'ec2 start-instances' "$STUB_LOG"

# ------------------------------------------------------------------
# 7. bonanza-up opens tunnels and --down closes them for real (L10).
printf '{"portForwardDocument":"bonanza-PortForward","bucket":"bucket"}' >"$STUB_DIR/config"
python3 - "$T/bin/aws" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
extra = '''  "ec2 describe-instances --filters"*) printf 'i-0123456789abcdef0\\tstopped\\tNone\\n' ;;
  "ec2 start-instances"*|"ec2 wait instance-running"*) ;;
  "ssm describe-instance-information"*) echo Online ;;
  "ssm get-parameters-by-path --path /bonanza/client"*) echo '{"Parameters":[{"Name":"/bonanza/client/client.key","Value":"KEY"},{"Name":"/bonanza/client/encryption-seed","Value":"SEED"}]}' ;;
  "ssm get-parameters-by-path --path /bonanza/public"*) echo '{"Parameters":[{"Name":"/bonanza/public/client.crt","Value":"CRT"},{"Name":"/bonanza/public/builder-platform.pub","Value":"B"},{"Name":"/bonanza/public/fetcher-platform.pub","Value":"F"},{"Name":"/bonanza/public/worker-platform.pub","Value":"W"}]}' ;;
'''
s = s.replace('  "ssm get-parameter --name /bonanza/"*)', extra + '  "ssm get-parameter --name /bonanza/"*)', 1)
open(p, 'w').write(s)
PY
printf '#!/bin/sh\necho "$*" >>"%s"\nprintf 415\n' "$T/curl.log" >"$T/bin/curl"
printf '#!/bin/sh\nexit 0\n' >"$T/bin/session-manager-plugin"
chmod +x "$T/bin/curl" "$T/bin/session-manager-plugin"
export XDG_CACHE_HOME=$T/cache
: >"$STUB_LOG"
"$root/client/bonanza-up" >/dev/null 2>&1
check "bonanza-up wrote a bazelrc with the worker key" grep -q 'repo_platform_exec_pkix_public_key=workers=W' "$T/cache/bonanza-aws/bonanza/bonanzarc"
sleep 1
# Running (not exited; a zombie counts as exited, since some sandboxes'
# PID 1 never reaps orphans).
alive() {
  local f p n=0
  for f in "$STUB_DIR"/plugin-*.pid; do
    p=$(cat "$f")
    if kill -0 "$p" 2>/dev/null && ! grep -q '^State:.*Z' "/proc/$p/status" 2>/dev/null; then n=$((n + 1)); fi
  done
  echo "$n"
}
before=$(alive)
"$root/client/bonanza-up" --down >/dev/null 2>&1
sleep 1
after=$(alive)
check "bonanza-up --down kills the plugin stand-ins ($before -> $after alive)" [ "$before$after" = 20 ]
check "bonanza-up --down terminates both SSM sessions, full IDs with dots (N5)" [ "$(grep -c 'ssm terminate-session --session-id dev.name@example.com-0a1b2cxyz89' "$STUB_LOG")" = 2 ]

# Idle close: only when nothing is connected to the forwarded ports. A
# listener on 8980 stands in for the plugin's local end.
python3 - "$T/hold" <<'PY' &
import os, socket, sys, time
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", 8980))
s.listen()
c = socket.create_connection(("127.0.0.1", 8980))
a, _ = s.accept()
open(sys.argv[1], "w").close()
while os.path.exists(sys.argv[1]):
    time.sleep(0.1)
c.close(); a.close(); s.close()
PY
for _ in $(seq 50); do [ -e "$T/hold" ] && break; sleep 0.1; done
check "idle close: the test connection is up" test -e "$T/hold"
rm -f "$STUB_DIR"/plugin-*.pid
: >"$STUB_LOG"
BONANZA_UP_IDLE_SECONDS=3 BONANZA_UP_POLL_SECONDS=1 "$root/client/bonanza-up" >/dev/null 2>&1
sleep 7
held=$(alive)
check "idle close: a silent open connection (a running build) keeps the tunnels ($held alive)" [ "$held" = 2 ]
rm -f "$T/hold"
sleep 8
left=$(alive)
check "idle close: tunnels close once nothing is connected ($left alive)" [ "$left" = 0 ]
check "idle close: ends both SSM sessions" [ "$(grep -c 'ssm terminate-session' "$STUB_LOG")" = 2 ]
rm -f "$STUB_DIR"/plugin-*.pid
BONANZA_UP_POLL_SECONDS=1 BONANZA_UP_KEEPALIVE_SECONDS=2 "$root/client/bonanza-up" --idle 0 >/dev/null 2>&1
: >"$T/curl.log"
sleep 6
check "keepalive: requests go through both tunnels" test "$(grep -c ':8980/' "$T/curl.log")" -ge 2 -a "$(grep -c ':8981/' "$T/curl.log")" -ge 2
check "idle close: --idle 0 keeps the tunnels" [ "$(alive)" = 2 ]
"$root/client/bonanza-up" --down >/dev/null 2>&1
check_not "bonanza-up: --idle refuses non-numbers" "$root/client/bonanza-up" --idle soon

# ------------------------------------------------------------------
# 7b. Claude Code cloud sessions: the IAM user and the setup script.
python3 - "$T/bin/aws" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
extra = '''  "cloudformation describe-stacks --stack-name bonanza-cloud-user") [ -e "$STUB_DIR/cloud-user" ] ;;
  "iam get-user --user-name bonanza-cloud") [ -e "$STUB_DIR/cloud-user" ] ;;
  "iam list-access-keys --user-name bonanza-cloud"*) printf 'AKIA1\\tAKIA2\\n' ;;
  "iam delete-access-key --user-name bonanza-cloud"*) ;;
  "cloudformation delete-stack --stack-name bonanza-cloud-user"|"cloudformation wait stack-delete-complete --stack-name bonanza-cloud-user") ;;
'''
s = s.replace('  "ssm get-parameter --name /bonanza/"*)', extra + '  "ssm get-parameter --name /bonanza/"*)', 1)
open(p, 'w').write(s)
PY
: >"$STUB_LOG"
out=$("$root/ops.sh" cloud-user 2>&1)
check "cloud-user: deploys the user with the client policy only" grep -q 'cloudformation deploy --stack-name bonanza-cloud-user .*ClientAccessPolicyArn=x-ClientAccessPolicyArn' "$STUB_LOG"
check "cloud-user: keeps the tunnel's host out of the secret" grep -q 'Leave out ssmmessages.eu-west-1.amazonaws.com' <<<"$out"
check_not "cloud-user: creates no access key itself" grep -q 'create-access-key' "$STUB_LOG"
check_not "cloud-user-delete: refuses without the user" "$root/ops.sh" cloud-user-delete
touch "$STUB_DIR/cloud-user"
: >"$STUB_LOG"
"$root/ops.sh" cloud-user-delete >/dev/null 2>&1
check "cloud-user-delete: both access keys, then the stack" [ "$(grep -oE 'delete-access-key .*|delete-stack .*' "$STUB_LOG" | awk '{print $NF}' | tr '\n' ' ')" = "AKIA1 AKIA2 bonanza-cloud-user " ]
rm -f "$STUB_DIR/cloud-user"
"$root/client/make-cloud-setup.sh" --region eu-west-1 >"$T/setup.sh"
check "cloud setup script: valid bash" bash -n "$T/setup.sh"
check "cloud setup script: carries this bonanza-up" cmp -s "$root/client/bonanza-up" <(sed -n "/^base64 -d /,/^END$/p" "$T/setup.sh" | sed '1d;$d' | base64 -d)
check_not "cloud setup script: refuses an odd region" "$root/client/make-cloud-setup.sh" --region 'x;id'

# ------------------------------------------------------------------
# 8. Cost-brake Lambda: all paths, with stubbed boto3 and a fixed clock.
if python3 - "$root/cloudformation/bonanza.yaml" "$here" <<'PY'
import datetime, os, sys, types, yaml
sys.path.insert(0, sys.argv[2])
from render_userdata import Loader
t = yaml.load(open(sys.argv[1]), Loader=Loader)
code = t["Resources"]["KillSwitchFunction"]["Properties"]["Code"]["ZipFile"]
calls, state = [], {}
class Client:
    def __init__(s, n): s.n = n
    def __getattr__(s, a):
        def f(**kw):
            calls.append((s.n, a))
            if a == "describe_instances":
                return {"Reservations": [{"Instances": [state["inst"]]}]}
            if a == "describe_budget":
                return {"Budget": {"CalculatedSpend": {"ActualSpend": {"Amount": state["spent"]}},
                                   "BudgetLimit": {"Amount": "150.0"}}}
            return {}
        return f
boto3 = types.ModuleType("boto3"); boto3.client = Client; sys.modules["boto3"] = boto3
os.environ.update(WORKER_ASG_NAME="w", CORE_INSTANCE_ID="i-1", ALERT_TOPIC_ARN="arn:t",
                  BUDGET_NAME="b", CORE_MAX_UPTIME_HOURS="12")
ns = {}
exec(code, ns)
UTC = datetime.timezone.utc
def run(event, now, inst, spent="0"):
    class FakeDT(datetime.datetime):
        @classmethod
        def now(cls, tz=None): return now
    fake = types.SimpleNamespace(datetime=FakeDT, timezone=datetime.timezone, timedelta=datetime.timedelta)
    ns["datetime"] = fake
    state.update(inst=inst, spent=spent)
    calls.clear()
    ctx = types.SimpleNamespace(invoked_function_arn="arn:aws:lambda:eu-west-1:123456789012:function:f")
    return ns["handler"](event, ctx), list(calls)
now = datetime.datetime(2026, 12, 18, 8, 5, tzinfo=UTC)
running = lambda h: {"State": {"Name": "running"}, "LaunchTime": now - datetime.timedelta(hours=h), "Tags": []}
r, c = run({"action": "core-stopped"}, now, running(1))
assert c == [("autoscaling", "update_auto_scaling_group")], c
r, c = run({"action": "check"}, now, running(13), "500")
assert ("ec2", "stop_instances") in c and "stopped_after" in r, (r, c)          # 4b
assert ("budgets", "describe_budget") not in c, c                                # check != budget
r, c = run({"action": "check"}, now, running(1), "500")
assert c == [("ec2", "describe_instances")], (r, c)
r, c = run({"action": "budget"}, now, running(1), "10")
assert r["spent"] == 10.0 and not r.get("killed"), r
r, c = run({"action": "budget"}, now, running(1), "151")
assert r.get("killed") and ("ec2", "create_tags") in c, (r, c)                  # 5, own check
killed = dict(running(1), Tags=[{"Key": "bonanza-killed", "Value": "true"}])
r, c = run({"action": "budget"}, now, killed, "151")
assert ("budgets", "describe_budget") not in c, c                                # already killed
r, c = run({"Records": [{"Sns": {"Message": "{}"}}]}, now, running(1))
assert r.get("killed"), r                                                        # 5, SNS
# Template wiring (N2, N3, N4, N5).
R = t["Resources"]
assert R["BudgetSchedule"]["Properties"]["ScheduleExpression"] == "cron(5 0/4 * * ? *)"
assert R["BudgetSchedule"]["Properties"]["Targets"][0]["Input"] == '{"action": "budget"}'
assert R["CheckSchedule"]["Properties"]["Targets"][0]["Input"] == '{"action": "check"}'
a = R["BrakesNotRunningAlarm"]["Properties"]
assert (a["MetricName"], a["ComparisonOperator"], a["TreatMissingData"], a["Threshold"]) == ("Invocations", "LessThanThreshold", "breaching", 1)
sub = R["ReleaseRole"]["Properties"]["AssumeRolePolicyDocument"]["Statement"][0]["Condition"]["StringEquals"]["token.actions.githubusercontent.com:sub"]
assert sub == {"Fn::Sub": "repo:${GitHubRepository}:environment:${GitHubReleaseEnvironment}:ref:refs/heads/main"}, sub
end = [x for x in R["ClientAccessPolicy"]["Properties"]["PolicyDocument"]["Statement"] if x.get("Sid") == "EndOwnSessions"][0]
assert end["Resource"] == "*" and end["Condition"]["StringLike"]["ssm:resourceTag/aws:ssmmessages:session-id"] == "${aws:userid}", end
PY
then ok "Lambda: core-stopped, uptime stop, budget check and kill, SNS kill; template wiring (M3, H2, N2-N5)"; else bad "Lambda paths / template wiring"; fi

# ------------------------------------------------------------------
# Scale-in protection of busy workers. Subdirectories stand in for the
# build directories that bonanza_worker attaches: both add a link.
runners=$(mktemp -d /dev/shm/runners.XXXXXX)
mkdir -p "$runners"/{0,1}/build
python3 -c 'import socket,time
s=socket.create_server(("127.0.0.2",8982)); time.sleep(60)' &
scheduler=$!
sleep 1
: >"$STUB_LOG"
WORKER_ASG_NAME=bonanza-workers INSTANCE_ID=i-1 CORE_IP=127.0.0.2 RUNNERS_DIR=$runners \
  INTERVAL=0.2 IDLE_CHECKS=3 CORE_TIMEOUT=4 "$here/../host/protect-busy.sh" >/dev/null 2>&1 &
protector=$!
calls() { grep -c -- "set-instance-protection --auto-scaling-group-name bonanza-workers --instance-ids i-1 $1\$" "$STUB_LOG"; }
sleep 2
check "protect-busy: an idle worker is not protected" [ "$(calls --protected-from-scale-in)/$(calls --no-protected-from-scale-in)" = 0/1 ]
mkdir "$runners/1/build/task"; sleep 1.5
check "protect-busy: a busy worker is protected, once" [ "$(calls --protected-from-scale-in)/$(calls --no-protected-from-scale-in)" = 1/1 ]
rmdir "$runners/1/build/task"; sleep 2
check "protect-busy: protection ends when idle" [ "$(calls --protected-from-scale-in)/$(calls --no-protected-from-scale-in)" = 1/2 ]
mkdir "$runners/0/build/task"; sleep 1.5
kill "$scheduler"; sleep 7
check "protect-busy: no protection without a scheduler" [ "$(calls --protected-from-scale-in)/$(calls --no-protected-from-scale-in)" = 2/3 ]
kill "$protector"; rm -rf "$runners"

# ------------------------------------------------------------------
# Cleanup of processes that actions leave behind. A file that lists the
# live ones among these stands in for the control group of a runner.
left=$(mktemp -d /dev/shm/leftovers.XXXXXX)
sleep 61 & own1=$!
bash -c 'trap "" TERM; sleep 62' & own2=$!
sleep 63 & other=$!
(while :; do
  for p in $own1 $own2 "$(cat "$left/runner" 2>/dev/null)"; do [ -n "$p" ] && kill -0 "$p" 2>/dev/null && echo "$p"; done >"$left/new"
  mv "$left/new" "$left/procs"; sleep 0.02
done) & lister=$!
sleep 0.3
# A shell that waits for the script stands in for bb_runner.
CGROUP_PROCS=$left/procs bash -c 'echo $$ >"$1/runner"; sleep 0.2; "$2"; echo $? >"$1/exit"' _ "$left" "$here/../host/kill-leftovers.sh"
alive() { kill -0 "$1" 2>/dev/null; }
check "kill-leftovers: kills what is left behind and spares the runner" [ "$(cat "$left/exit")" = 0 ]
check "kill-leftovers: processes are gone" eval '! alive $own1 && ! alive $own2'
check "kill-leftovers: leaves processes of others alone" alive "$other"
check "kill-leftovers: refuses to run outside of a runner" eval '! "$here/../host/kill-leftovers.sh" 2>/dev/null'
kill "$lister" "$other"; rm -rf "$left"

check "runners stop after the worker" grep -qx "Before=bonanza-worker.service" "$here/../host/units/worker/bonanza-runner@.service"

echo
echo "$pass passed, $fail failed"
[ "$fail" = 0 ]
