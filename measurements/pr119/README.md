# Measurement of PR #119 (storage leases and incarnation changes)

Variants: M = upstream main 9ca3fef6; A = the same binary again (A/A control);
P = 9ca3fef6 with c527f49a merged. Both binaries have a patch that only adds log
lines (tools/patch.py). The scripts assume they are in /home/user/bench.

Setup: demo cluster, 4 shards x 2 replicas, 2 storage frontends polling every
10 s, started 5 s apart. The builder uses frontend 1; the client, worker,
fetcher and scheduler use frontend 2. Target: bb-storage's //cmd/bb_storage.
Machine: a VM with 4 vCPUs and 15 GB of RAM, shared by all processes.

- tools/rounds.sh: 5 rounds of the edit workload and of a shard restart.
- tools/burst.sh: 12 short shard restart trials per variant.
- tools/warm.sh: 12 more rounds of edits 2-5, with a machine speed check.

Caveat: burst.log's "recovered_after" is wrong for M 5, M 9, A 1, A 5, A 9, P 1
and P 9. In those trials the builder crashed on a nil pointer in
newValueEncodingOptionsFactory(), which main has as well, so the build stalled.

## Follow-up: polling again after a partial poll

tools/fix.sh compares M2 (= M), P2 (= P) and F2 (P plus a change that lets
rejected requests trigger polling again after a partial poll, at most once per
second). It does 12 short restart trials and 6 rounds of edits per variant.
results/fix.txt is the output of tools/fixstat.py; trials in which the builder
crashed are marked CRASH and are not part of the recovery times. Ignore
fix.log's "recovered_after" for those.
