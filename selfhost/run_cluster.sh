#!/bin/bash
# Launch the Bonanza demo cluster from a copied runfiles tree (arg: build dir, e.g. .../selfhost/main).
# Session-local: the fetcher goes through the local distdir proxy on 127.0.0.1:41400.
set -eu
B=$1
SH=/tmp/claude-0/s/202318017199/scratchpad/selfhost
pgrep -f "mitmdump.*41400" >/dev/null || (cd $SH && nohup ../venv/bin/mitmdump -q --listen-host 127.0.0.1 --listen-port 41400 --mode upstream:$HTTPS_PROXY --set ssl_verify_upstream_trusted_ca=/root/.ccr/ca-bundle.crt --set confdir=$SH/mitmconf --allow-hosts '^github\.com(:443)?$' -s distdir_addon.py > mitm.log 2>&1 &)
export SSL_CERT_FILE=$SH/ca-bundle-with-mitm.pem
export RUNFILES_DIR=$B/demo.runfiles
exec $B/demo
