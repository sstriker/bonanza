"""Converts a graph of the synthetic graph generator to the input of
TestStep9FanOut (pkg/model/evaluation/step9_test.go).

Usage: python3 -I graph_to_bin.py GENERATOR_DIR GRAPH.npz OUT.bin

GENERATOR_DIR is the generator/ directory of the graph generator
(sstriker/20261213-graph-generator, 16e16e8), whose glib module reads
the graph. Every key gets the tier of pkg/model/analysis/frontier.go
that its type belongs to, or none.

Output, little endian: b"S9G1", uint32 keys, uint64 edges, int8 tier
per key (-1: none, 0 source, 1 repo, 2 loading, 3 analysis, 4
execution, 5 completion, 6 top), uint8 flags per key (1: overridden),
int64 indptr[keys + 1], int32 indices[edges]. Key 0 is the root.
"""

import struct
import sys

import numpy as np

TIERS = {
    'source': ['SourceTree', 'ActionEncoders', 'AnalysisEncoders', 'BuiltinsModuleNames',
               'DirectoryAccessParameters', 'DirectoryCreationParameters', 'FileAccessParameters',
               'FileCreationParameters', 'ModuleRegistryUrls', 'ModuleWithLocalOverride',
               'ModuleWithLocalOverrideRootDirectory', 'ModulesWithLocalOverrides',
               'RegisteredFetchPlatform', 'RegisteredRepoPlatform', 'RootModule',
               'RuleImplementationWrappersIdentifiers', 'StarlarkValueEncoders'],
    'repo': ['ModuleExtensionRepos', 'PackagesAtAndBelow', 'FilesInPackage'],
    'loading': ['Package', 'CompiledBzlFile', 'PackageDependencies'],
    'analysis': ['ConfiguredTarget', 'TargetProvider', 'ResolvedToolchains'],
    'execution': ['TargetActionResult', 'FilesRoot'],
    'completion': ['TargetCompletion'],
    'top': ['BuildResult', 'QueryResult'],
}
ORDER = ['source', 'repo', 'loading', 'analysis', 'execution', 'completion', 'top']


def main():
    generator_dir, graph_path, out_path = sys.argv[1:]
    sys.path.insert(0, generator_dir)
    import glib
    g = glib.load(graph_path)
    tier_of_type = {}
    for i, name in enumerate(ORDER):
        for t in TIERS[name]:
            tier_of_type[t] = i
    vocab_tiers = np.array([tier_of_type.get(t, -1) for t in g['vocab']], np.int8)
    tier = vocab_tiers[g['typ']]
    n = len(g['typ'])
    indptr = np.ascontiguousarray(g['indptr'], '<i8')
    indices = np.ascontiguousarray(g['indices'], '<i4')
    if g['vocab'][g['typ'][0]] != 'BuildResult':
        raise SystemExit('key 0 is not the root')
    with open(out_path, 'wb') as f:
        f.write(b'S9G1' + struct.pack('<IQ', n, len(indices)))
        f.write(tier.astype(np.int8).tobytes())
        f.write(g['ov'].astype(np.uint8).tobytes())
        f.write(indptr.tobytes())
        f.write(indices.tobytes())
    counts = {name: int((tier == i).sum()) for i, name in enumerate(ORDER)}
    print('%d keys, %d edges, %d overridden, tiers %s, %d not in the frontier' % (
        n, len(indices), int(g['ov'].sum()), counts, int((tier < 0).sum())))


if __name__ == '__main__':
    main()
