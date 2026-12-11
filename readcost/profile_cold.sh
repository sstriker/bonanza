#!/bin/bash
# profile_cold.sh [variant]   (variant = p92fix (default) | combined-nocache | ...)
# Derived from profile_noop.sh. Profiles the COLD build only: consecutive 120 s CPU profiles of
# builder, frontend and all four shards for the whole build (merged afterwards), plus whole-machine
# CPU from /proc/stat so that action CPU (bb_runner children, not counted by `ps times`) shows up
# as "other". Needs the machine to itself: ~10 minutes.
#
# Starts a fresh demo cluster from a COPY of the prebuilt binaries (the copy only differs in the
# shard config: diagnostics server with pprof + Prometheus on :9990-:9993), runs cold, edit1, edit2
# unprofiled, then profiles the no-op build: 60 s CPU profiles of builder, frontend and all four
# shards at the same time, metrics of all six processes before/after, allocation profiles after.
# For #47's layout: BONANZA_GRAPHLET_HOIST_LARGE=4 ./profile_noop.sh baserec
set -u
V=${1:-p92fix}
R=/home/user/bench92/readcost; SRC=/home/user/bench92/bin/$V; G=$R/bin-prof-$V; O=$R/profcold-$V
W=/home/user/bench92/src/bb-storage; T=//cmd/bb_storage; F=pkg/util/error_logger.go
SH=/tmp/claude-0/s/202318017199/scratchpad/selfhost; KEYS=/home/user/bench92/p92/deployments/demo; S=/root/bonanza_demo
PORTS="9980 9981 9990 9991 9992 9993"; NAME=(builder frontend shard0 shard1 shard2 shard3)
pgrep -f "bazel|/demo$" > /dev/null && { echo "something else is running (bazel or a demo cluster); refusing"; exit 1; }
[ -x $SH/run_cluster.sh ] || { echo "missing $SH/run_cluster.sh (session scratchpad was cleaned): recreate it as in scripts/record.sh"; exit 1; }

rm -rf $G $O; mkdir -p $O; cp -a $SRC $G
sys() { awk '/^cpu /{print ($2+$3+$4+$7+$8)/100}' /proc/stat; }
J=$G/demo.runfiles/_main/deployments/demo/bonanza_storage_shard.jsonnet
python3 - $J <<'P'
import sys
p=sys.argv[1]; s=open(p).read()
add="""  global: { diagnosticsHttpServer: {
    httpServers: [{ listenAddresses: [':999' + shard], authenticationPolicy: { allow: {} } }],
    enablePrometheus: true,
    enablePprof: true,
  } },
"""
i=s.index("  grpcServers:"); open(p,'w').write(s[:i]+add+s[i:])
P

stop_cluster() { pkill -f "$G/demo"; for i in $(seq 1 30); do pgrep -f "$G/demo" > /dev/null || break; sleep 1; done; pkill -9 -f "$G/demo"; sleep 1; fusermount -u $S/bonanza_worker_mount 2>/dev/null; true; }
bn() { (cd $W && exec $G/bonanza_bazel build \
  --remote_cache=unix://$S/bonanza_storage_frontend.sock --remote_executor=unix://$S/bonanza_scheduler_clients.sock \
  --remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s= \
  --remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI= \
  --remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4= \
  --remote_executor_client_private_key=$KEYS/bonanza_bazel.key.pem --remote_executor_client_certificate_chain=$KEYS/bonanza_bazel.cert.pem \
  --repo_platform_exec_pkix_public_key=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw= \
  --repo_platform_os_arch=amd64 --repo_platform_os_name=linux \
  --repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --repo_env=HTTPS_PROXY=$HTTPS_PROXY --repo_env=GIT_SSL_CAINFO=/root/.ccr/ca-bundle.crt --keep_going $T); }
cpu() { ps -eo times=,args= | awk -v g="$G/" 'index($2,g)==1 {n=split($2,a,"/"); c[a[n]]+=$1} END {for (k in c) printf "%s=%d ", k, c[k]; print ""}'; }
metrics() { i=0; for p in $PORTS; do curl -s --noproxy '*' -m 20 http://127.0.0.1:$p/metrics > $O/metrics_$1_${NAME[$i]}.txt; i=$((i+1)); done; }
fetch() { i=0; for p in $PORTS; do curl -s --noproxy '*' -m $3 -o $O/$1_${NAME[$i]}.pb.gz "http://127.0.0.1:$p/debug/pprof/$2" & i=$((i+1)); done; }

stop_cluster; rm -rf $S; (cd $W && git checkout -q -- $F)
nohup setsid $SH/run_cluster.sh $G > $O/cluster.log 2>&1 < /dev/null & disown
for i in $(seq 1 60); do [ "$(pgrep -f "$G/demo" | wc -l)" -ge 11 ] && mount | grep -q bonanza_worker_mount && break; sleep 1; done; sleep 5
curl -s --noproxy '*' -m 5 -o /dev/null http://127.0.0.1:9990/metrics || { echo "shard diagnostics server is not up; see $O/cluster.log"; stop_cluster; exit 1; }
metrics before_cold; start=$(date +%s); s0=$(sys)
bn > $O/cold.log 2>&1 &
BN=$!
k=0; while kill -0 $BN 2>/dev/null; do fetch cpu$k 'profile?seconds=120' 150; wait $(jobs -p | grep -v "^$BN$") 2>/dev/null; k=$((k+1)); done
wait $BN; rc=$?
echo "$V cold rc=$rc wall=$(( $(date +%s) - start ))s machine_cpu=$(echo "$(sys) - $s0" | bc)s cpu(cumulative): $(cpu)" | tee -a $O/summary.txt
sleep 5; metrics after_cold
fetch allocs 'allocs' 30; wait
(cd $W && git checkout -q -- $F); stop_cluster

B=$G/demo.runfiles/_main/cmd
bin() { case $1 in builder) echo $B/bonanza_builder/bonanza_builder_/bonanza_builder;; frontend) echo $B/bonanza_storage_frontend/bonanza_storage_frontend_/bonanza_storage_frontend;; *) echo $B/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard;; esac; }
for n in builder frontend shard0 shard1 shard2 shard3; do
  go tool pprof -proto $(bin $n) $O/cpu[0-9]*_$n.pb.gz > $O/cpu_$n.pb.gz 2>/dev/null
done
for n in builder frontend shard0; do
  go tool pprof -top -nodecount=70 $(bin $n) $O/cpu_$n.pb.gz > $O/cpu_$n.top.txt 2>&1
  go tool pprof -top -cum -nodecount=90 $(bin $n) $O/cpu_$n.pb.gz > $O/cpu_$n.cum.txt 2>&1
  go tool pprof -sample_index=alloc_space -top -nodecount=40 $(bin $n) $O/allocs_$n.pb.gz > $O/allocs_$n.top.txt 2>&1
  # shares of the suspects named in read-cost.md, as % of the process' CPU samples
  for f in 'ed25519|edwards25519' 'sha256|sha512' 'syscall|runtime.futex|epoll' 'runtime.mallocgc|runtime.gcBgMarkWorker|runtime.scanobject' \
           'grpc/internal/transport|http2' 'proto.*[Mm]arshal|protobuf' 'leaserenewing|renewLease' 'UpdateTag' 'UploadObject|flatbacked' 'blockdevice|ReadAt|pread' 'prometheus|otel'; do
    printf '%-10s %-70s %s\n' $n "$f" "$(go tool pprof -top -cum -focus="$f" $(bin $n) $O/cpu_$n.pb.gz 2>/dev/null | grep -m1 'Showing nodes accounting')"
  done
done | tee $O/suspects.txt
echo PROFILEDONE $O
