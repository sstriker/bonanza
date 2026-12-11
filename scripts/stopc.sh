#!/bin/bash
# stop the cluster started from variant dir $1
G=$1
pkill -f "$G/demo"; for i in $(seq 1 30); do pgrep -f "$G/demo" > /dev/null || break; sleep 1; done
pkill -9 -f "$G/demo"; sleep 1; fusermount -u /root/bonanza_demo/bonanza_worker_mount 2>/dev/null; true
