#!/usr/bin/env bash
# Offline tests for the development host: the idle watchdog (from the
# rendered user data, against a fake /proc), dev.sh (against a stubbed
# AWS CLI) and the dev host's brakes Lambda (stubbed boto3).
#
#   tools/test-dev-host.sh
set -uo pipefail
export PYTHONDONTWRITEBYTECODE=1
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
pass=0
fail=0
ok() { pass=$((pass + 1)); echo "PASS $*"; }
bad() { fail=$((fail + 1)); echo "FAIL $*"; }
check() { local name=$1; shift; if "$@"; then ok "$name"; else bad "$name"; fi; }
check_not() { local name=$1; shift; if "$@"; then bad "$name"; else ok "$name"; fi; }

mkdir -p "$T/ud"
python3 "$here/render_userdata.py" "$root/cloudformation/dev-host.yaml" "$T/ud" >/dev/null
wd=$T/ud/dev/usr/local/sbin/dev-idle-watchdog

# ------------------------------------------------------------------
# 0. Boot script: root never writes inside dev's home (dev controls it).
boot=$T/ud/dev/usr/local/sbin/dev-host-boot
offenders=$(grep -n '/work/home/dev/' "$boot" | grep -v -E '^[0-9]+: *#|asdev |missing |sudo -iu dev|\[ ! -x /work/home/dev/' || true)
check "boot: every write inside /work/home/dev goes through runuser -u dev ($offenders)" test -z "$offenders"
check "boot: asdev is runuser -u dev" grep -q 'asdev() { runuser -u dev -- "\$@"; }' "$boot"
check "boot: refuses a symlinked home" grep -q '\[ -L /work/home/dev \]' "$boot"
check "bazeliskrc: fallback version, so .bazelversion wins" grep -qx 'USE_BAZEL_FALLBACK_VERSION=silent:9.3.3' "$T/ud/dev/usr/local/share/dev-host/bazeliskrc"
check_not "bazeliskrc: no USE_BAZEL_VERSION override" grep -q '^USE_BAZEL_VERSION=' "$T/ud/dev/usr/local/share/dev-host/bazeliskrc"
dropin=$T/ud/dev/etc/systemd/system/user@1500.service.d/10-work.conf
check "user@1500 waits for dev-host-boot (/work)" grep -qx 'After=dev-host-boot.service' "$dropin"
check "user@1500 requires dev-host-boot" grep -qx 'Requires=dev-host-boot.service' "$dropin"
# The missing() helper as dev: copies when absent, keeps dev's file, skips a dangling link.
h=$T/home; mkdir -p "$h"
cp=$T/ud/dev/usr/local/share/dev-host/bazeliskrc
sh -c '[ -e "$1" ] || [ -L "$1" ] || install -D -m 0644 "$2" "$1"' _ "$h/a/b/.bazeliskrc" "$cp"
check "missing(): installs into a new directory" test -s "$h/a/b/.bazeliskrc"
echo mine >"$h/a/b/.bazeliskrc"
sh -c '[ -e "$1" ] || [ -L "$1" ] || install -D -m 0644 "$2" "$1"' _ "$h/a/b/.bazeliskrc" "$cp"
check "missing(): keeps dev's own file" grep -qx mine "$h/a/b/.bazeliskrc"
ln -s "$T/target-must-not-appear" "$h/link"
sh -c '[ -e "$1" ] || [ -L "$1" ] || install -D -m 0644 "$2" "$1"' _ "$h/link" "$cp"
check "missing(): doesn't write through a dangling symlink" test ! -e "$T/target-must-not-appear"

# ------------------------------------------------------------------
# 1. Idle watchdog.
proc=$T/proc
mkdir -p "$proc"
tick=$(getconf CLK_TCK)
fake_proc() { # PID COMM CPU_SECONDS [STARTTIME [CMDLINE]]
  mkdir -p "$proc/$1"
  echo "$2" >"$proc/$1/comm"
  printf '%s\0' "${5:-$2}" >"$proc/$1/cmdline"
  local t=$(( $3 * tick ))
  # Fields after "(comm)": state ppid pgrp session tty tpgid flags minflt
  # cminflt majflt cmajflt utime stime cutime cstime prio nice threads
  # itrealvalue starttime ...
  echo "$1 ($2) S 1 1 1 0 -1 0 0 0 0 0 $t 0 0 0 20 0 1 0 ${4:-1000} 0 0" >"$proc/$1/stat"
}
run_wd() { # UPTIME_SECONDS SESSIONS_CMD
  echo "$1 100.0" >"$proc/uptime"
  rm -f "$T/poweroff"
  DEV_PROC=$proc DEV_STATE=$T/state DEV_IDLE_MINUTES=60 DEV_SESSIONS_CMD=$2 \
    DEV_POWEROFF="touch $T/poweroff" python3 "$wd" >>"$T/wd.log" 2>&1
}
printf '#!/bin/sh\necho 0\n' >"$T/no-sessions"; printf '#!/bin/sh\necho 1\n' >"$T/one-session"
printf '#!/bin/sh\nexit 255\n' >"$T/sessions-fail"; chmod +x "$T"/no-sessions "$T"/one-session "$T"/sessions-fail
run_wd 600 "$T/no-sessions"
check_not "watchdog: no stop before IdleMinutes of uptime" test -e "$T/poweroff"
run_wd 10000 "$T/no-sessions"
check "watchdog: stops after IdleMinutes with no activity since boot" test -e "$T/poweroff"
run_wd 10000 "$T/one-session"
check_not "watchdog: an SSM session keeps it up" test -e "$T/poweroff"
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
fake_proc 4242 java 300 5000
run_wd 10000 "$T/no-sessions"
check_not "watchdog: a busy bazel server (new, 300 s CPU) keeps it up" test -e "$T/poweroff"
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
run_wd 10000 "$T/no-sessions"
check "watchdog: the same server, idle since, doesn't" test -e "$T/poweroff"
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
fake_proc 4300 claude 1 6000
run_wd 10000 "$T/no-sessions"   # first sighting: 1 s < 2 s threshold
fake_proc 4300 claude 1 6000
run_wd 10000 "$T/no-sessions"
check "watchdog: an idle 'claude remote-control' (no CPU) doesn't keep it up" test -e "$T/poweroff"
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
fake_proc 4300 claude 30 6000
run_wd 10000 "$T/no-sessions"
check_not "watchdog: a working claude (29 s CPU) keeps it up" test -e "$T/poweroff"
echo $(( $(date +%s) - 120 )) >"$T/state/last-activity"
run_wd 10000 "$T/no-sessions"
check_not "watchdog: recent activity keeps it up" test -e "$T/poweroff"
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
run_wd 10000 "$T/sessions-fail"
check "watchdog: failing session listing counts as none" test -e "$T/poweroff"
fake_proc 4500 node 90 8000 /work/home/dev/.vscode-server/bin/abc/node
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
run_wd 10000 "$T/sessions-fail"
check "watchdog: a busy VS Code server process doesn't keep it up" test -e "$T/poweroff"
fake_proc 4400 cc1plus 5 7000
echo $(( $(date +%s) - 7200 )) >"$T/state/last-activity"
run_wd 10000 "$T/sessions-fail"
check_not "watchdog: a compiler (cc1plus) keeps it up" test -e "$T/poweroff"

if python3 - "$wd" <<'PY'
import subprocess, sys, types
ns = {"__name__": "watchdog"}
exec(open(sys.argv[1]).read(), ns)
ns["imds"] = lambda path: {"instance-id": "i-dev", "placement/region": "eu-west-1"}[path]
seen = []
def run(cmd, **kw):
    seen.append(cmd)
    return types.SimpleNamespace(stdout="1\n")
ns["subprocess"] = types.SimpleNamespace(run=run)
n = ns["sessions"]()
assert n == 1 and seen[0][:4] == ["aws", "ssm", "describe-sessions", "--region"] and "eu-west-1" in seen[0] and "key=Target,value=i-dev" in seen[0], seen
PY
then ok "watchdog: the session lookup passes the instance's region and ID"; else bad "watchdog session lookup command"; fi

# ------------------------------------------------------------------
# 2. dev.sh against a stubbed AWS CLI.
mkdir -p "$T/bin" "$T/stub"
cat >"$T/bin/aws" <<'EOF'
#!/usr/bin/env bash
echo "aws $*" >>"$STUB_LOG"
S=$STUB_DIR
case "$*" in
  "sts get-caller-identity --query Arn --output text") echo arn:aws:sts::123456789012:assumed-role/AWSReservedSSO_AdministratorAccess_x/admin ;;
  "configure get region") echo eu-west-1 ;;
  "cloudformation describe-stacks --stack-name bonanza") echo ok ;;
  "cloudformation describe-stacks --stack-name bonanza-dev") [ -e "$S/dev-exists" ] || exit 254; echo ok ;;
  "cloudformation describe-stacks --stack-name bonanza-dev --query Stacks[0].StackStatus --output text")
    [ -e "$S/dev-exists" ] || exit 254; cat "$S/dev-status" 2>/dev/null || echo UPDATE_COMPLETE ;;
  "cloudformation delete-stack --stack-name bonanza-dev") rm -f "$S/dev-exists" ;;
  "cloudformation wait stack-delete-complete"*) ;;
  "ec2 describe-snapshots"*) echo snap-1 ;;
  "cloudformation describe-stacks --stack-name bonanza --query"*)
    k=$(sed -n "s/.*OutputKey=='\([A-Za-z]*\)'.*/\1/p" <<<"$*"); case $k in CoreInstanceId) echo i-core ;; AlertTopicArn) echo arn:topic ;; BucketName) echo cluster-bucket ;; esac ;;
  "cloudformation describe-stacks --stack-name bonanza-dev --query Stacks[0].Outputs"*)
    [ -e "$S/dev-exists" ] || exit 254
    k=$(sed -n "s/.*OutputKey=='\([A-Za-z]*\)'.*/\1/p" <<<"$*")
    if [ -e "$S/no-outputs" ]; then echo None; else case $k in InstanceId) echo i-dev ;; DataVolumeId) echo vol-dev ;; esac; fi ;;
  "cloudformation describe-stacks --stack-name bonanza-dev --query Stacks[0].Parameters"*)
    k=$(sed -n "s/.*ParameterKey=='\([A-Za-z0-9]*\)'.*/\1/p" <<<"$*"); cat "$S/param-$k" 2>/dev/null || echo "p-$k" ;;
  "cloudformation describe-stack-resource --stack-name bonanza --logical-resource-id "*)
    case $6 in Vpc) echo vpc-1 ;; SubnetA) echo subnet-a ;; SubnetB) echo subnet-b ;; esac ;;
  "ec2 describe-instance-type-offerings"*) printf 'eu-west-1b\teu-west-1c\n' ;;
  "ec2 describe-subnets --subnet-ids subnet-a"*) echo eu-west-1a ;;
  "ec2 describe-subnets --subnet-ids subnet-b"*) echo eu-west-1b ;;
  "ssm get-parameter --name /aws/service/"*) echo ami-0123456789abcdef0 ;;
  "ec2 describe-instance-types"*) echo 16 ;;
  "service-quotas get-service-quota"*) echo 64.0 ;;
  "cloudformation deploy"*) ;;
  "ec2 describe-instances --instance-ids "*" --query Reservations[0].Instances[0].State.Name --output text") cat "$S/state-$4" 2>/dev/null || echo stopped ;;
  "ec2 describe-instances --instance-ids "*"--query Reservations[0].Instances[0].Tags"*) cat "$S/killed-$4" 2>/dev/null || echo None ;;
  "ec2 delete-tags"*|"ec2 start-instances"*|"ec2 stop-instances"*|"ec2 wait "*) ;;
  "ssm describe-instance-information"*) echo Online ;;
  "ssm send-command"*) echo cmd-1 ;;
  "ssm get-command-invocation"*"--query Status"*) echo Success ;;
  "ssm get-command-invocation"*) printf 'ok\t\n' ;;
  "ssm start-session"*) ;;
  *) echo "stub: unexpected: aws $*" >&2; exit 99 ;;
esac
EOF
chmod +x "$T/bin/aws"
export PATH="$T/bin:$PATH" STUB_LOG="$T/aws.log" STUB_DIR="$T/stub"
dev() { "$root/dev.sh" "$@" 2>&1; }

: >"$STUB_LOG"
dev deploy >/dev/null
check "deploy (new): picks the subnet whose AZ offers the type (subnet-b)" grep -q 'SubnetId=subnet-b' "$STUB_LOG"
check "deploy (new): passes the cluster's network, core, topic and bucket" \
  grep -q 'MainStackName=bonanza VpcId=vpc-1 SubnetId=subnet-b CoreInstanceId=i-core AlertTopicArn=arn:topic ClusterBucket=cluster-bucket AmiId=ami-0123456789abcdef0 InstanceType=m7i.4xlarge' "$STUB_LOG"
touch "$STUB_DIR/dev-exists"
echo ami-0aaaaaaaaaaaaaaaa >"$STUB_DIR/param-AmiId"
out=$(dev deploy --param AmiId=ami-0bbbbbbbbbbbbbbbb)
check "deploy (update): refuses an AMI change" grep -q 'would replace the dev host' <<<"$out"
echo m7i.4xlarge >"$STUB_DIR/param-InstanceType"; echo subnet-a >"$STUB_DIR/param-SubnetId"
: >"$STUB_LOG"
dev deploy --param IdleMinutes=90 >/dev/null
check "deploy (update): keeps subnet and AMI, passes IdleMinutes" grep -q 'SubnetId=subnet-a .*AmiId=ami-0aaaaaaaaaaaaaaaa .*IdleMinutes=90' "$STUB_LOG"

echo true >"$STUB_DIR/killed-i-core"
: >"$STUB_LOG"
out=$(dev up)
check "up: refuses when only the core is tagged killed (N6)" grep -q 'kill switch is engaged' <<<"$out"
echo running >"$STUB_DIR/state-i-dev"
out=$(dev connect)
check "connect: refuses while the cluster is killed, even if the host runs (N6)" grep -q 'kill switch is engaged' <<<"$out"
check_not "connect: ... no session" grep -q 'start-session' "$STUB_LOG"
rm -f "$STUB_DIR/state-i-dev"
echo true >"$STUB_DIR/killed-i-dev"
: >"$STUB_LOG"
out=$(dev up)
check "up: refuses while the cluster kill switch is engaged" grep -q 'kill switch is engaged' <<<"$out"
check_not "up: ... and starts nothing" grep -q 'start-instances' "$STUB_LOG"
rm -f "$STUB_DIR/killed-i-core"
: >"$STUB_LOG"
dev up >/dev/null
check "up: after the cluster is restored, clears the tag and starts" grep -q 'ec2 delete-tags --resources i-dev --tags Key=bonanza-killed' "$STUB_LOG"
check "up: ... start-instances i-dev" grep -q 'ec2 start-instances --instance-ids i-dev' "$STUB_LOG"
rm -f "$STUB_DIR/killed-i-dev"

echo running >"$STUB_DIR/state-i-dev"
: >"$STUB_LOG"
dev connect >/dev/null
check "connect: tmux as dev via AWS-StartInteractiveCommand" \
  grep -qF 'ssm start-session --target i-dev --document-name AWS-StartInteractiveCommand --parameters {"command":["sudo -iu dev tmux new-session -A -s main"]}' "$STUB_LOG"
: >"$STUB_LOG"
dev admin-shell >/dev/null
check "admin-shell: plain SSM shell (ssm-user, sudo)" grep -qx 'aws ssm start-session --target i-dev' "$STUB_LOG"
out=$(dev ssh-config)
check "ssh-config: SSH-over-SSM block for the instance" grep -q 'ProxyCommand aws ssm start-session --region eu-west-1 --target %h --document-name AWS-StartSSHSession --parameters portNumber=%p' <<<"$out"
check "ssh-config: HostName is the instance" grep -q 'HostName i-dev' <<<"$out"
echo "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample+key/0= me@laptop" >"$T/good.pub"
echo "ssh-ed25519 AAAA'; rm -rf / #" >"$T/evil.pub"
: >"$STUB_LOG"
dev ssh-config --key "$T/good.pub" >/dev/null
check "ssh-config --key: installs a valid key with SSM" grep -q 'ssm send-command' "$STUB_LOG"
# shellcheck disable=SC2016 # a literal $d/$f in the command sent to the host
check "ssh-config --key: writes as dev (runuser), refuses symlinks" grep -q 'runuser -u dev -- sh -c.*\[ -L \$d \] || \[ -L \$f \]' "$STUB_LOG"
check_not "ssh-config --key: no root chown/chmod in dev's home" grep -q 'chown\|chmod' "$STUB_LOG"
: >"$STUB_LOG"
out=$(dev ssh-config --key "$T/evil.pub")
check "ssh-config --key: rejects a key with shell characters" grep -q "doesn't look like an SSH public key" <<<"$out"
check_not "... and sends nothing" grep -q 'send-command' "$STUB_LOG"

# Failed first deploy (N7) and teardown (N8).
echo ROLLBACK_COMPLETE >"$STUB_DIR/dev-status"
: >"$STUB_LOG"
out=$(dev deploy)
check "deploy: a ROLLBACK_COMPLETE stack is deleted first, with a message" grep -q 'first deploy failed' <<<"$out"
check "deploy: ... then deployed again" grep -q 'cloudformation deploy' "$STUB_LOG"
check "deploy: ... delete before deploy" [ "$(grep -n 'delete-stack\|cloudformation deploy' "$STUB_LOG" | head -n 1 | grep -c delete-stack)" = 1 ]
rm -f "$STUB_DIR/dev-status"
touch "$STUB_DIR/dev-exists"
: >"$STUB_LOG"
out=$(echo bonanza-dev | dev teardown)
check "teardown: prints how to find the snapshot" grep -q 'aws ec2 describe-snapshots --region eu-west-1 --owner-ids self --filters Name=volume-id,Values=vol-dev' <<<"$out"
check "teardown: reports the snapshot" grep -q 'Snapshot(s) of /work: snap-1' <<<"$out"
check_not "teardown: no CLI waiter (it times out on large snapshots)" grep -q 'wait stack-delete-complete' "$STUB_LOG"
touch "$STUB_DIR/dev-exists" "$STUB_DIR/no-outputs"
out=$(echo bonanza-dev | dev teardown)
check "teardown: works without an instance or volume (failed deploy)" grep -q 'stack deleted' <<<"$out"
rm -f "$STUB_DIR/no-outputs"; touch "$STUB_DIR/dev-exists"

# ------------------------------------------------------------------
# 3. The dev host's brakes Lambda.
if python3 - "$root/cloudformation/dev-host.yaml" "$here" <<'PY'
import datetime, os, sys, types, yaml
sys.path.insert(0, sys.argv[2])
from render_userdata import Loader
t = yaml.load(open(sys.argv[1]), Loader=Loader)
code = t["Resources"]["BrakesFunction"]["Properties"]["Code"]["ZipFile"]
calls, insts = [], {}
class Client:
    def __init__(s, n): s.n = n
    def __getattr__(s, a):
        def f(**kw):
            calls.append((s.n, a))
            if a == "describe_instances":
                return {"Reservations": [{"Instances": [insts[kw["InstanceIds"][0]]]}]}
            return {}
        return f
boto3 = types.ModuleType("boto3"); boto3.client = Client; sys.modules["boto3"] = boto3
os.environ.update(DEV_INSTANCE_ID="i-dev", CORE_INSTANCE_ID="i-core",
                  ALERT_TOPIC_ARN="arn:t", MAX_UPTIME_HOURS="14")
ns = {}
exec(code, ns)
now = datetime.datetime.now(datetime.timezone.utc)
def inst(state, hours=1, killed=False):
    return {"State": {"Name": state}, "LaunchTime": now - datetime.timedelta(hours=hours),
            "Tags": [{"Key": "bonanza-killed", "Value": "true"}] if killed else []}
def run(dev, core):
    insts.update({"i-dev": dev, "i-core": core}); calls.clear()
    return ns["handler"]({}, None), list(calls)
r, c = run(inst("stopped"), inst("stopped", killed=True))
assert ("ec2", "stop_instances") not in c, c
r, c = run(inst("running"), inst("stopped", killed=True))
assert r == {"stopped": "kill switch"} and ("ec2", "create_tags") in c and ("ec2", "stop_instances") in c, (r, c)
r, c = run(inst("running", 15), inst("running"))
assert r["stopped"] == "uptime" and ("ec2", "stop_instances") in c, (r, c)
r, c = run(inst("running", 2), inst("running"))
assert ("ec2", "stop_instances") not in c, (r, c)
# The core host can't be read: the uptime stop must still work (N9).
def run_broken_core(dev):
    insts.update({"i-dev": dev}); insts.pop("i-core", None); calls.clear()
    return ns["handler"]({}, None), list(calls)
r, c = run_broken_core(inst("running", 15))
assert r["stopped"] == "uptime", (r, c)
r, c = run_broken_core(inst("running", 2))
assert "up" in r and ("ec2", "stop_instances") not in c, (r, c)
PY
then ok "dev brakes Lambda: kill switch, max uptime, no-op cases"; else bad "dev brakes Lambda"; fi

echo
echo "$pass passed, $fail failed"
[ "$fail" = 0 ]
