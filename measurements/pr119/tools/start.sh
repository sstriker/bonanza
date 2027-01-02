#!/bin/bash
cd /home/user/bench/mitm
nohup setsid ../venv/bin/mitmdump -q --listen-host 127.0.0.1 --listen-port 41400 --mode upstream:$HTTPS_PROXY --set ssl_verify_upstream_trusted_ca=/root/.ccr/ca-bundle.crt --set confdir=/home/user/bench/mitm/conf -s addon.py > mitm.log 2>&1 < /dev/null &
sleep 4; cat /root/.ccr/ca-bundle.crt conf/mitmproxy-ca-cert.pem > ca.pem
