#!/bin/bash
# MEASUREMENT ONLY. Launch the demo cluster from a copied runfiles tree (arg: dir with demo, demo.runfiles).
# github.com archive downloads of the fetcher are answered from /tmp/distdir by a local mitmproxy.
set -eu
D=$(cd "$(dirname "$0")" && pwd)
B=$1; Q=${QM_DIR:-/home/user/qm}; SH=$Q/selfhost
mkdir -p $SH
# Without the mitmproxy virtualenv (generated workspaces of step 7 fetch nothing from github.com), the
# fetcher uses the sandbox's proxy directly.
if [ ! -x $Q/venv/bin/mitmdump ]; then export RUNFILES_DIR=$B/demo.runfiles; exec $B/demo; fi
if ! pgrep -f "mitmdump.*41400" >/dev/null; then
  (cd $SH && nohup $Q/venv/bin/mitmdump -q --listen-host 127.0.0.1 --listen-port 41400 --mode upstream:$HTTPS_PROXY \
    --set ssl_verify_upstream_trusted_ca=/root/.ccr/ca-bundle.crt --set confdir=$SH/mitmconf \
    --allow-hosts '^github\.com(:443)?$' -s $D/distdir_addon.py > $Q/mitm.log 2>&1 &)
  for i in $(seq 1 30); do [ -f $SH/mitmconf/mitmproxy-ca-cert.pem ] && break; sleep 1; done
fi
cat /root/.ccr/ca-bundle.crt $SH/mitmconf/mitmproxy-ca-cert.pem > $SH/ca-bundle-with-mitm.pem
export SSL_CERT_FILE=$SH/ca-bundle-with-mitm.pem
export HTTPS_PROXY=http://127.0.0.1:41400 https_proxy=http://127.0.0.1:41400
export RUNFILES_DIR=$B/demo.runfiles
exec $B/demo
