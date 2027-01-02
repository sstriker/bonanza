#!/bin/bash
# build.sh <variant tree suffix>...: build demo cluster and client with Bazel; copy to bin/<variant>
set -u
M=/home/user/m151
for V in "$@"; do cd $M/src-$V
$M/tools/bazel --output_base=$M/ob build --distdir=/tmp/distdir --disk_cache=$M/dc //deployments/demo //cmd/bonanza_bazel > $M/logs/build_$V.log 2>&1 || { echo "build $V failed"; grep -E 'ERROR|FAILED' -A8 $M/logs/build_$V.log | head -40; tail -5 $M/logs/build_$V.log; exit 1; }
G=$M/bin/$V; rm -rf $G; mkdir -p $G
cp -L bazel-bin/deployments/demo/demo $G/ && cp -rL bazel-bin/deployments/demo/demo.runfiles $G/ && cp -L bazel-bin/cmd/bonanza_bazel/bonanza_bazel_/bonanza_bazel $G/
echo "built $V $(git rev-parse --short HEAD)"; tail -3 $M/logs/build_$V.log; done
python3 - "$M" "$@" <<'P'
import sys,glob,os
m=sys.argv[1]
for v in sys.argv[2:]:
    for p in glob.glob(f'{m}/bin/{v}/demo.runfiles/*/deployments/demo/bonanza_builder.jsonnet'):
        s=open(p).read(); a="  minimumCachedGraphletHeight: 6,\n"; assert a in s
        if v!='B': s=s.replace(a,a+"  maximumResidentKeys: std.extVar('MEASURE_RESIDENT'),\n  maximumAwaitingUploadKeys: std.extVar('MEASURE_AWAITING'),\n")
        # The sizes of the object caches, which the demo sets to 1e9 and 2e9.
        s=s.replace('sizeBytes: 1e9,\n  },\n  bufferedObjectsLimit',"sizeBytes: std.extVar('MEASURE_PARSED'),\n  },\n  bufferedObjectsLimit").replace('sizeBytes: 2e9',"sizeBytes: std.extVar('MEASURE_BUFFERED')")
        os.chmod(p,0o644); open(p,'w').write(s); print('patched',p)
P
