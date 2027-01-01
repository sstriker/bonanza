#!/bin/bash
# Profiled runs for M and B+, all suites; not used for the timing tables.
cd /home/user/bench; export PROF=1
for s in stress abseil bonanza; do for v in M Bp; do ./run1.sh prof$v $PWD/bin/$v 0 $s; done; done
