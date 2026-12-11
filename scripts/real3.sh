#!/bin/bash
cd /home/user/bench92
W=/home/user/bench92/src/bb-storage
scripts/record.sh real-base /home/user/bench92/bin/baserec $W //cmd/bb_storage pkg/util/error_logger.go
BONANZA_GRAPHLET_HOIST_LARGE=4 scripts/record.sh real-p47 /home/user/bench92/bin/baserec $W //cmd/bb_storage pkg/util/error_logger.go
scripts/record.sh real-p92 /home/user/bench92/bin/p92rec $W //cmd/bb_storage pkg/util/error_logger.go
rm -rf /root/bonanza_demo
echo REAL3DONE
