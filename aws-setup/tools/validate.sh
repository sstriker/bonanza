#!/usr/bin/env bash
# Offline validation of everything in this directory. Needs no AWS
# account. Tools that are missing are reported as SKIP.
#
#   tools/validate.sh [BONANZA_GIT_DIR]
#
# With BONANZA_GIT_DIR (and Go), also runs tools/check-configs.sh, which
# evaluates the Jsonnet configs against upstream's configuration
# messages.
#
# Tools: cfn-lint, shellcheck, yamllint, actionlint, cloud-init (for
# "cloud-init schema"), systemd-analyze, python3 with PyYAML.
set -uo pipefail
export PYTHONDONTWRITEBYTECODE=1
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
cd "$root" || exit 1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
results=()
record() { results+=("$1 $2"); printf '%s %s\n' "$1" "$2"; }
have() { command -v "$1" >/dev/null 2>&1; }

template=cloudformation/bonanza.yaml
devtemplate=cloudformation/dev-host.yaml
cloudtemplate=cloudformation/cloud-user.yaml

# CloudFormation.
for t in "$template" "$devtemplate" "$cloudtemplate"; do
  if have cfn-lint; then
    if cfn-lint --regions eu-west-1 us-east-1 -- "$t"; then
      record PASS "cfn-lint $t"
    else
      record FAIL "cfn-lint $t"
    fi
  else
    record SKIP "cfn-lint (not installed)"
  fi
  size=$(wc -c <"$t")
  if [ "$size" -le 51200 ]; then
    record PASS "$t is $size bytes (aws cloudformation deploy limit without S3: 51200)"
  else
    record FAIL "$t is $size bytes, above 51200: it would need --s3-bucket"
  fi
done

# User data: render, check size, schema, and the scripts in it.
if python3 "$here/render_userdata.py" "$template" "$work"; then
  record PASS "user data renders and fits in 16 KB"
  for role in core worker; do
    if have cloud-init; then
      if cloud-init schema --config-file "$work/$role-user-data.yaml" --annotate; then
        record PASS "cloud-init schema ($role)"
      else
        record FAIL "cloud-init schema ($role)"
      fi
    else
      record SKIP "cloud-init schema ($role): cloud-init not installed"
    fi
  done
else
  record FAIL "user data rendering"
fi
if python3 "$here/render_userdata.py" "$devtemplate" "$work"; then
  record PASS "dev host user data renders and fits in 16 KB"
  if have cloud-init; then
    if cloud-init schema --config-file "$work/dev-user-data.yaml" --annotate; then
      record PASS "cloud-init schema (dev)"
    else
      record FAIL "cloud-init schema (dev)"
    fi
  fi
  if python3 -m py_compile "$work/dev/usr/local/sbin/dev-idle-watchdog"; then
    record PASS "dev idle watchdog compiles"
  else
    record FAIL "dev idle watchdog"
  fi
else
  record FAIL "dev host user data rendering"
fi

# Lambda code embedded in the template.
if python3 -c '
import sys, yaml
sys.path.insert(0, sys.argv[3])
from render_userdata import Loader
t = yaml.load(open(sys.argv[1]), Loader=Loader)
open(sys.argv[2], "w").write(t["Resources"]["KillSwitchFunction"]["Properties"]["Code"]["ZipFile"])
t = yaml.load(open(sys.argv[4]), Loader=Loader)
open(sys.argv[5], "w").write(t["Resources"]["BrakesFunction"]["Properties"]["Code"]["ZipFile"])
' "$template" "$work/kill_switch.py" "$here" "$devtemplate" "$work/dev_brakes.py" &&
   python3 -m py_compile "$work/kill_switch.py" "$work/dev_brakes.py"; then
  record PASS "Lambda code (cluster brakes, dev host brakes) compiles"
else
  record FAIL "kill switch Lambda code"
fi

# Shell.
shell_files=(deploy.sh ops.sh dev.sh lib/admin.sh client/bonanza-up client/make-cloud-setup.sh release/*.sh host/*.sh tools/*.sh
  "$work"/dev/usr/local/sbin/dev-host-boot "$work"/dev/usr/local/bin/dev-setup "$work"/dev/etc/profile.d/dev-host.sh)
for f in "$work"/core/usr/local/sbin/* "$work"/worker/usr/local/sbin/*; do
  [ -f "$f" ] && shell_files+=("$f")
done
if have shellcheck; then
  if shellcheck -x -P SCRIPTDIR -s bash "${shell_files[@]}"; then
    record PASS "shellcheck (${#shell_files[@]} files, including the scripts in the user data)"
  else
    record FAIL "shellcheck"
  fi
else
  record SKIP "shellcheck (not installed)"
fi
for f in "${shell_files[@]}"; do
  bash -n "$f" || record FAIL "bash -n $f"
done

# YAML and workflows.
if have yamllint; then
  if yamllint -d '{extends: relaxed, rules: {line-length: {max: 200}}}' github/workflows/*.yml "$template"; then
    record PASS "yamllint"
  else
    record FAIL "yamllint"
  fi
else
  record SKIP "yamllint (not installed)"
fi
if have actionlint; then
  if actionlint -shellcheck "$(command -v shellcheck || true)" github/workflows/*.yml; then
    record PASS "actionlint"
  else
    record FAIL "actionlint"
  fi
else
  record SKIP "actionlint (not installed)"
fi

# systemd units (from the release and from the user data), with stub
# binaries so that verify only judges the unit files.
if have systemd-analyze; then
  for role in core worker dev; do
    units=$work/units-$role
    mkdir -p "$units"
    [ "$role" = dev ] || cp host/units/"$role"/* "$units/"
    cp -R "$work/$role"/etc/systemd/system/. "$units/"
    if [ "$role" = dev ]; then
      cp "$work"/dev/usr/local/share/dev-host/*.service "$units/claude-remote-control@x.service"
      # The drop-in for dev's user manager, verified on the system's user@.service.
      [ -f /usr/lib/systemd/system/user@.service ] && cp /usr/lib/systemd/system/user@.service "$units/user@1500.service"
    fi
    # The template unit needs an instance name to be verified.
    [ -f "$units/bonanza-shard@.service" ] && cp "$units/bonanza-shard@.service" "$units/bonanza-shard@a0.service"
    sed -i -e 's#/opt/bonanza/current/bin/[a-z_]*#/bin/true#' \
           -e 's#/usr/local/sbin/bonanza-[a-z-]*#/bin/true#' \
           -e 's#/usr/local/sbin/dev-[a-z-]*#/bin/true#' -e 's#%h/.npm-global/bin/claude#/bin/true#' "$units"/*
    (cd "$units" && shopt -s nullglob && systemd-analyze verify --man=no ./*[!@].service ./*.timer ./*.target) >"$work/verify-$role.log" 2>&1
    [ -n "${VERBOSE:-}" ] && cat "$work/verify-$role.log"
    # Units that only exist on the hosts (snapd, mounts) are expected to be missing.
    grep -v -E 'snapd\.seeded\.service|\.mount|Failed to load configuration|not found\.?$' "$work/verify-$role.log" >"$work/verify-$role.err" || true
    if [ -s "$work/verify-$role.err" ]; then
      cat "$work/verify-$role.err"
      record FAIL "systemd-analyze verify ($role units)"
    else
      record PASS "systemd-analyze verify ($role units)"
    fi
  done
else
  record SKIP "systemd-analyze (not installed)"
fi

# Offline regression tests with a stubbed AWS CLI.
if "$here/test-dev-host.sh"; then
  record PASS "dev host offline tests (tools/test-dev-host.sh)"
else
  record FAIL "dev host offline tests (tools/test-dev-host.sh)"
fi
if "$here/test-offline.sh"; then
  record PASS "offline regression tests (tools/test-offline.sh)"
else
  record FAIL "offline regression tests (tools/test-offline.sh)"
fi

# Jsonnet configs against the real configuration messages.
if [ $# -ge 1 ] && have go; then
  if "$here/check-configs.sh" "$1"; then
    record PASS "configs evaluate into the binaries' configuration messages"
  else
    record FAIL "check-configs.sh"
  fi
else
  record SKIP "check-configs.sh (pass a Bonanza git checkout; needs Go)"
fi

echo
echo "Summary:"
printf '  %s\n' "${results[@]}"
for r in "${results[@]}"; do
  case $r in FAIL*) exit 1 ;; esac
done
