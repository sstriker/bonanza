#!/usr/bin/env python3
"""MEASUREMENT ONLY. protocheck.py <build_pb2 dir> <file> streamed|proto [label output]: parse query output
with Bazel's build.proto, check that every message is initialized (all required fields set), and compare
the target names with --output=label."""
import sys
sys.path.insert(0, sys.argv[1])
import build_pb2
from google.protobuf.internal.decoder import _DecodeVarint32

data = open(sys.argv[2], 'rb').read()
targets = []
if sys.argv[3] == 'streamed':
    pos = 0
    while pos < len(data):
        n, pos = _DecodeVarint32(data, pos)
        t = build_pb2.Target()
        t.ParseFromString(data[pos:pos + n])
        pos += n
        targets.append(t)
else:
    r = build_pb2.QueryResult()
    r.ParseFromString(data)
    targets = list(r.target)
bad = [t for t in targets if not t.IsInitialized()]
kinds = {}
for t in targets:
    k = build_pb2.Target.Discriminator.Name(t.type)
    kinds[k] = kinds.get(k, 0) + 1
attrs = sum(len(t.rule.attribute) for t in targets if t.HasField('rule'))
print(f'{len(targets)} targets parsed, {len(bad)} not initialized, kinds {kinds}, {attrs} attributes')
if len(sys.argv) > 4:
    def name(t):
        for f in ('rule', 'source_file', 'generated_file', 'package_group'):
            if t.HasField(f):
                return getattr(t, f).name
    labels = [l.strip() for l in open(sys.argv[4]) if l.strip()]
    got = [name(t) for t in targets]
    norm = lambda l: l if ':' in l.split('//', 1)[1] else l + ':' + l.rsplit('/', 1)[-1]
    print('names equal to --output=label' if [norm(x) for x in got] == [norm(x) for x in labels] else 'names DIFFER from --output=label')
