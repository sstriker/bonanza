#!/usr/bin/env python3
"""Translate a Bazel 9.3.3 Skyframe dump (+ aquery) into a Bonanza-style key graph (reference-graphs.md §4.3).

usage: translate.py <dump.sky.pkl.gz> <aquery.json.gz> <recorded.full.txt | profile.json> <out.full.txt> [--report out.json]
(profile.json: rec_profile.py output, the only parts of the recording the translator reads)

Output is in the format of a Bonanza recording after complete_graph.py, so graphstats.py and the F6 model
scripts read it unchanged:  key type lookup-flag override-flag fingerprint dep,dep,...

Every Bonanza key carries a class:
  T  translated   one key per Skyframe node (or aquery action/artifact); edges follow Skyframe edges
  S  synthesised  no Skyframe node exists; built from a template per Bazel edge or per label
  C  constant     the fixed singleton keys every Bonanza build has
The recorded graph is used for three things only: the names of the singleton types, the fixed singleton
dependencies of each type (edges that exist for >=90% of keys of the type), and the size/height/degree fields
of fingerprints, which are sampled per type.

Value digests: the patched Bazel prints "sha=<digest>" per node (content digest of the value). A key's fingerprint
hashes its name and the digests of the Skyframe nodes behind it, so two translated dumps of consecutive builds
differ exactly in the keys whose value changed. Keys marked derived (input roots, file sets, provider lookups,
action results keyed by their inputs) take a Merkle digest over their dependencies; SourceTree keys take one over
the files below them.
"""
import sys, re, gzip, pickle, json, hashlib, collections, struct

P_CT = re.compile(r'ConfiguredTargetKey\{label=(.*?), config=(null|BuildConfigurationKey\[([0-9a-f]+)\])')
P_FILE = re.compile(r'^FILE:\[(.*?)\]/\[(.*)\]$')
P_ART = re.compile(r'^ARTIFACT:File:\[(.*?)\[source\]\](.*)$')
P_AE = re.compile(r'actionIndex=(\d+)\}$')
FLATTEN = 128   # nested sets up to this many files are listed in the parent
ROOT_READS = True   # --precise-root-reads turns correction 1 off
SEED = '0'          # --seed=N: another draw of the sampled value sizes
WORKSPACE = 'bb-storage'   # --workspace=<directory name of the main repository>
TOUCH = {}          # --touch=<file listing 'path' (main repo) or 'repo//path' per line>[:salt]: these source files count as changed
ASSUME_OUT = False  # --assume-outputs-change: without execution nodes, an action's result changes whenever its inputs do (upper bound)
NAMES = None        # --names=<out.tsv.gz>: write key id and readable key name per line
TOP = None          # --top=<label>: the requested target, needed for analysis-only dumps (no BUILD_DRIVER node)


def split_label(l):
    repo = ''
    if l.startswith('@@'): repo, l = l[2:].split('//', 1)
    else: l = l[2:]
    pkg, _, name = l.partition(':')
    return repo, pkg, name

def root_repo(root):
    if '/external/' in root: return root.split('/external/', 1)[1]
    if root.endswith('/' + WORKSPACE) or '/execroot/' in root: return ''
    return None

class Graph:
    def __init__(self):
        self.idx = {}; self.typ = []; self.deps = []; self.name = []; self.cls = []; self.src = []; self.derived = []
    def k(self, typ, ident='', cls='T', src=(), derived=False):
        n = typ + '|' + ident
        i = self.idx.get(n)
        if i is None:
            i = len(self.typ); self.idx[n] = i; self.typ.append(typ); self.deps.append(set()); self.name.append(n)
            self.cls.append(cls); self.src.append(list(src)); self.derived.append(derived)
        return i
    def e(self, a, b):
        if a != b and b is not None: self.deps[a].add(b)

def translate(sky, aq, rec_stats):
    names, fn, deps, val = sky['names'], sky['fn'], sky['deps'], sky.get('val', {})
    n = len(names); G = Graph(); k = G.k; e = G.e
    byfn = collections.defaultdict(list)
    for i in range(n): byfn[fn[i]].append(i)
    nid = {names[i]: i for i in range(n)}

    # ---- constants (class C) -------------------------------------------------------------------------------
    OV = k('Override', cls='C')
    READERS = ['AnalysisEncoders', 'StarlarkValueEncoders', 'ActionEncoders', 'DirectoryAccessParameters',
               'DirectoryCreationParameters', 'FileCreationParameters', 'BuiltinsModuleNames', 'RootModule',
               'RepoEnvironmentVariables', 'RegisteredRepoPlatform', 'RegisteredFetchPlatform', 'ModuleRegistryUrls',
               'ModulesWithLocalOverrides', 'RuleImplementationWrappersIdentifiers']
    C = {t: k(t, cls='C') for t in READERS}
    for t in READERS: e(C[t], OV)
    for t, ds in {'FileAccessParameters': ['FileCreationParameters'], 'RegisteredRepoPlatformOperatingSystem': ['RegisteredRepoPlatform'],
                  'ModulesWithOverrides': [], 'ModulesWithMultipleVersions': [], 'ModulesWithRemoteOverrides': ['StarlarkValueEncoders', 'RootModule', 'FileCreationParameters'],
                  'StableInputRootPath': ['RegisteredRepoPlatform', 'FileCreationParameters', 'ActionEncoders', 'RepoEnvironmentVariables', 'DirectoryCreationParameters', 'DirectoryAccessParameters'],
                  'RuleImplementationWrappers': ['RuleImplementationWrappersIdentifiers'], 'EmptyDefaultInfo': ['StarlarkValueEncoders', 'FileCreationParameters', 'BuiltinsModuleNames'],
                  'ModuleRoughBuildList': ['RootModule', 'ModuleRegistryUrls'], 'ModuleFinalBuildList': [], 'UsedModuleExtensions': ['StarlarkValueEncoders', 'RootModule', 'FileCreationParameters'],
                  'RegisteredToolchains': ['StarlarkValueEncoders', 'AnalysisEncoders', 'RootModule'], 'RegisteredExecutionPlatforms': ['StarlarkValueEncoders', 'AnalysisEncoders', 'RootModule'],
                  'CompatibleExecutionPlatforms': [], 'BuildResult': ['StarlarkValueEncoders', 'AnalysisEncoders', 'RootModule', 'FileCreationParameters', 'BuiltinsModuleNames']}.items():
        C[t] = k(t, cls='C')
        for d in ds: e(C[t], C[d])
    e(C['FileAccessParameters'], C['FileCreationParameters'])
    e(C['ModulesWithOverrides'], C['ModulesWithRemoteOverrides']); e(C['ModulesWithOverrides'], C['ModulesWithLocalOverrides'])
    e(C['ModulesWithMultipleVersions'], C['ModulesWithOverrides']); e(C['ModuleRoughBuildList'], C['ModulesWithRemoteOverrides'])
    e(C['ModuleRoughBuildList'], C['ModulesWithOverrides']); e(C['ModuleFinalBuildList'], C['ModuleRoughBuildList'])
    e(C['ModuleRoughBuildList'], C['FileAccessParameters']); e(C['UsedModuleExtensions'], C['ModulesWithMultipleVersions']); e(C['UsedModuleExtensions'], C['FileAccessParameters'])
    e(C['CompatibleExecutionPlatforms'], C['RegisteredExecutionPlatforms']); e(C['RegisteredToolchains'], C['ModulesWithMultipleVersions']); e(C['RegisteredToolchains'], C['FileAccessParameters'])
    e(C['RegisteredExecutionPlatforms'], C['ModulesWithMultipleVersions']); e(C['RegisteredExecutionPlatforms'], C['FileAccessParameters'])
    # fixed singleton deps per type, measured on the recording: child type has one key and >=90% of parents have the edge
    T = rec_stats['types']; FIX = collections.defaultdict(list)
    for et, c in rec_stats['edge_types'].items():
        a, b = et.split('>')
        if T[b]['count'] == 1 and T[a]['count'] > 1 and c >= 0.9 * T[a]['count'] and b in C: FIX[a].append(b)
    def fix(i):
        for b in FIX[G.typ[i]]: e(i, C[b])
        return i

    # ---- repositories and the source tree --------------------------------------------------------------------
    repo_ext = {}; repo_kind = {}
    for i in byfn['REPO_DEFINITION']:
        r = names[i].split(':@@', 1)[1]
        ext = [names[d].split(':', 1)[1] for d in deps[i] if fn[d] == 'SINGLE_EXTENSION']
        if ext: repo_ext[r] = ext[0]; repo_kind[r] = 'ext'
    spec_modules = set(re.search(r'moduleKey=([^@,\]]+)', names[i]).group(1) for i in byfn['REPO_SPEC'])
    def kind(r):
        if r in repo_kind: return repo_kind[r]
        m = r[:-1] if r.endswith('+') else r
        repo_kind[r] = 'http' if (r.endswith('+') and m.split('+')[0] in spec_modules) else 'local'
        return repo_kind[r]
    module_file = {}
    for i in byfn['MODULE_FILE']:
        mk = re.search(r'moduleKey=([^\]]+)\]', names[i]).group(1); module_file[mk] = i
    def http_file(what, src=()): return fix(k('HttpFileContents', what, src=src))
    def module_contents(m):
        new = ('ModuleDotBazelContents|' + m) not in G.idx
        i = k('ModuleDotBazelContents', m, src=[v for mk, v in module_file.items() if mk.split('@')[0] == m][:1])
        if new:
            e(i, C['ModulesWithOverrides'])
            if m in spec_modules: e(i, C['ModuleFinalBuildList']); e(i, http_file('module:' + m))
            else: e(i, source_tree('', 'MODULE.bazel')) if m == '<root>' else None
        return i
    def ext_repos(ext):
        new = ('ModuleExtensionRepos|' + ext) not in G.idx
        i = fix(k('ModuleExtensionRepos', ext, src=[nid[x] for x in ('SINGLE_EXTENSION_EVAL:' + ext,) if x in nid]))
        if new:
            u = k('UsedModuleExtension', ext, src=[nid[x] for x in ('SINGLE_EXTENSION_USAGES:' + ext,) if x in nid]); e(u, C['UsedModuleExtensions']); e(i, u)
            for x in ('SINGLE_EXTENSION_EVAL:' + ext,):
                for d in deps[nid[x]] if x in nid else []:
                    # Correction 1: Bonanza's extension evaluation reads workspace files through the whole root tree
                    # (f6-design.md 4.7), so the key depends on the root SourceTree, not on the file Bazel recorded.
                    t = repo_root('') if (ROOT_READS and fn[d] == 'FILE' and file_node(d)[0] == '') else tr(d)
                    if t is not None: e(i, t)
        return i
    def repo_mapping(r):
        if kind(r) == 'ext':
            i = fix(k('ModuleExtensionRepoMapping', repo_ext[r])); e(i, ext_repos(repo_ext[r])); return i
        m = r.split('+')[0] or '<root>'
        new = ('ModuleRepoMapping|' + m) not in G.idx
        i = fix(k('ModuleRepoMapping', m, src=[nid[x] for x in ('REPOSITORY_MAPPING:Key{repoName=@@' + r + '}',) if x in nid]))
        if new:
            e(i, module_contents(m)); o = fix(k('ModuleExtensionRepoOverrides', m, cls='S')); e(o, module_contents(m)); e(i, o)
        return i
    def canonical_repo(frm, to):
        if frm == to or to is None or frm is None: return None
        i = k('CanonicalRepoName', frm + '>' + to, cls='S')
        if not G.deps[i]: e(i, repo_mapping(frm)); e(i, C['AnalysisEncoders'])
        return i
    env_var = lambda v, src=(): fix(k('RepoEnvironmentVariable', v, src=src))
    def repo_root(r):
        new = ('SourceTree|' + r + '//') not in G.idx
        i = fix(k('SourceTree', r + '//', src=[nid[x] for x in ('REPOSITORY_DIRECTORY:@@' + r,) if x in nid]))
        if not new: return i
        if kind(r) == 'ext':
            m = fix(k('ModuleExtensionRepo', r, src=[nid[x] for x in ('REPO_DEFINITION:@@' + r,) if x in nid])); e(m, ext_repos(repo_ext[r])); e(i, m)
            a = fix(k('ActionResult', 'repo:' + r, cls='S')); e(a, fix(k('RawActionResult', 'repo:' + r, cls='S'))); e(i, a)
            for t in ('StarlarkValueEncoders', 'FileCreationParameters', 'RootModule', 'StableInputRootPath', 'BuiltinsModuleNames'): e(i, C[t])
            for x in ('REPOSITORY_DIRECTORY:@@' + r, 'REPO_DEFINITION:@@' + r):
                for d in deps[nid[x]] if x in nid else []:
                    if fn[d] == 'REPOSITORY_ENVIRONMENT_VARIABLE': e(i, env_var(names[d].split(':', 1)[1], [d]))
                    elif fn[d] == 'BZL_LOAD': e(i, tr(d))
        elif kind(r) == 'http':
            m = r.split('+')[0]
            h = k('HttpArchiveContents', m); a = fix(k('ArchiveContents', m)); e(h, a); e(h, http_file('archive:' + m)); e(i, h)
            module_contents(m)
        else:
            e(i, k('ModuleWithLocalOverrideRootDirectory', r)); e(G.idx['ModuleWithLocalOverrideRootDirectory|' + r], OV)
        return i
    def source_tree(r, rel, src=()):
        if r is None: return None
        if rel in ('', '.'): return repo_root(r)
        key = 'SourceTree|' + r + '//' + rel
        i = G.idx.get(key)
        if i is None:
            i = fix(k('SourceTree', r + '//' + rel, src=src)); e(i, source_tree(r, rel.rpartition('/')[0]))
        elif src: G.src[i] = list(set(G.src[i]) | set(src))
        return i
    def file_node(i):
        m = P_FILE.match(names[i])
        return (root_repo(m.group(1)), m.group(2)) if m else (None, None)

    # ---- loading -------------------------------------------------------------------------------------------
    memo = {}
    def tr(i):
        """Bonanza key for Skyframe node i, or None when the node has no counterpart."""
        if i in memo: return memo[i]
        f = fn[i]; r = None
        if f == 'BZL_LOAD':
            lab = re.search(r'label=(.*?), isBuildPrelude', names[i]).group(1); repo, pkg, nm = split_label(lab)
            r = fix(k('CompiledBzlFile', lab, src=[i])); memo[i] = r
            e(r, source_tree(repo, (pkg + '/' if pkg else '') + nm, src=[d for d in deps[i] if fn[d] == 'FILE']))
            for d in deps[i]:
                if fn[d] == 'BZL_LOAD':
                    e(r, tr(d)); e(r, canonical_repo(repo, split_label(re.search(r'label=(.*?), isBuildPrelude', names[d]).group(1))[0]))
        elif f == 'PACKAGE':
            lab = names[i].split(':', 1)[1]; repo, pkg, _ = split_label(lab)
            r = fix(k('Package', lab, src=[i])); memo[i] = r
            e(r, source_tree(repo, pkg)); ra = fix(k('RepoDefaultAttrs', repo)); e(ra, source_tree(repo, 'REPO.bazel')); e(r, ra)
            for d in deps[i]:
                if fn[d] == 'BZL_LOAD':
                    e(r, tr(d)); e(r, canonical_repo(repo, split_label(re.search(r'label=(.*?), isBuildPrelude', names[d]).group(1))[0]))
                elif fn[d] == 'GLOBS':
                    g = k('Glob', lab, src=[d]); fp = fix(k('FilesInPackage', lab, derived=True)); e(fp, source_tree(repo, pkg)); e(g, fp); e(g, C['DirectoryAccessParameters']); e(r, g)
        elif f == 'FILE':
            repo, rel = file_node(i); r = source_tree(repo, rel, src=[i] + [d for d in deps[i] if fn[d] == 'FILE_STATE']) if repo is not None else None
        elif f == 'REPOSITORY_DIRECTORY': r = repo_root(names[i].split(':@@', 1)[1])
        elif f == 'REPOSITORY_ENVIRONMENT_VARIABLE': r = env_var(names[i].split(':', 1)[1], [i])
        elif f == 'TOOLCHAIN_RESOLUTION':
            r = k('ResolvedToolchains', names[i], src=[i]); memo[i] = r; e(r, C['CompatibleExecutionPlatforms'])
            for d in deps[i]:
                if fn[d] == 'SINGLE_TOOLCHAIN_RESOLUTION': e(r, tr(d))
        elif f == 'SINGLE_TOOLCHAIN_RESOLUTION':
            r = fix(k('CompatibleToolchainsForType', names[i], src=[i]))
            ty = re.search(r'toolchainType=([^,\]\}]+)', names[i]); t = fix(k('RegisteredToolchainsForType', ty.group(1) if ty else '?', cls='S')); e(t, C['RegisteredToolchains']); e(r, t)
        memo[i] = r
        return r

    # ---- analysis ------------------------------------------------------------------------------------------
    ctinfo = {}
    for i in byfn['CONFIGURED_TARGET']:
        m = P_CT.search(names[i]); ctinfo[i] = (m.group(1), m.group(3) or 'null')
    def ct_children(i, seen=None):
        out = []
        for d in deps[i]:
            if fn[d] == 'CONFIGURED_TARGET': out.append(d)
            elif fn[d] == 'ASPECT':
                seen = seen or set()
                if d not in seen: seen.add(d); out.extend(ct_children(d, seen))
        return out
    top = [i for i in byfn['BUILD_DRIVER']]
    topct = [d for t in top for d in deps[t] if fn[d] == 'CONFIGURED_TARGET']
    if not topct:   # analysis-only dump: the top-level configured target is the one without CT parents
        par = collections.Counter(d for i in byfn['CONFIGURED_TARGET'] + byfn['ASPECT'] for d in deps[i])
        topct = [i for i in byfn['CONFIGURED_TARGET'] if not par[i] and ctinfo[i][1] != 'null' and (TOP is None or ctinfo[i][0] == TOP)]
    real = set(topct); st = list(topct)
    while st:
        x = st.pop()
        for d in ct_children(x):
            if d not in real: real.add(d); st.append(d)
    tcroots = set(d for f in ('REGISTERED_TOOLCHAINS', 'REGISTERED_EXECUTION_PLATFORMS') for i in byfn[f] for d in deps[i] if fn[d] == 'CONFIGURED_TARGET')
    tcset = set(tcroots); st = list(tcroots)
    while st:
        x = st.pop()
        for d in ct_children(x):
            if d not in tcset: tcset.add(d); st.append(d)
    def cfg_of(i): return ctinfo[i][1] if i in real else ('null' if ctinfo[i][1] == 'null' else 'tc')
    def target(lab):
        i = k('Target', lab, cls='S')
        if not G.deps[i]:
            repo, pkg, _ = split_label(lab); p = nid.get('PACKAGE:' + ('@@' + repo if repo else '') + '//' + pkg)
            e(i, C['AnalysisEncoders'])
            if p is not None: e(i, tr(p)); G.src[i] = [p]
        return i
    rule_ct = {}
    def providers(d, parent_cfg):
        dl, _ = ctinfo[d]; dc = cfg_of(d); variant = dc if dc != 'null' else parent_cfg
        tp = k('TargetProviders', dl + '|' + variant, cls='S', derived=True)
        if not G.deps[tp]:
            ti = k('TargetIncomingEdgeTransition', dl + '|' + variant, cls='S'); e(ti, target(dl)); e(tp, ti)
            # iterative: the CT itself is filled in by the worklist below
            pending.append(d); e(tp, ct_key(d))
        return tp
    def ct_key(i):
        lab, _ = ctinfo[i]; j = k('ConfiguredTarget', lab + '|' + cfg_of(i), src=[i])
        if i not in G.src[j]: G.src[j].append(i)   # collapsed configurations: the key changes when any of them does
        return j
    # worklist instead of recursion (chains are long)
    pending = list(topct); done = set()
    # toolchain registration: one TargetProvider per registered toolchain declaration
    RT = C['RegisteredToolchains']
    for d in sorted(tcroots):
        dl, _ = ctinfo[d]
        v = fix(k('VisibleTarget', '//>' + dl + '|tc', cls='S')); e(v, target(dl)); e(RT, v); e(RT, target(dl))
        tpv = k('TargetProvider', dl + '|tc|DeclaredToolchainInfo', cls='S', derived=True); e(RT, tpv)
    for m in spec_modules: e(RT, module_contents(m)); e(C['RegisteredExecutionPlatforms'], module_contents(m)); e(C['UsedModuleExtensions'], module_contents(m))
    def run():
        while pending:
            i = pending.pop()
            if i in done: continue
            done.add(i); ct_fill(i)
    def ct_fill(i):
        lab, _ = ctinfo[i]; c = cfg_of(i)
        j = fix(k('ConfiguredTarget', lab + '|' + c, src=[i]))
        if i not in G.src[j]: G.src[j].append(i)
        rule_ct[j] = c != 'null'
        e(j, target(lab)); repo, pkg, _ = split_label(lab); frompkg = repo + '//' + pkg
        bzl = [d for d in deps[i] if fn[d] == 'BZL_LOAD']
        for d in bzl: e(j, tr(d))
        if c != 'null':
            for t in ('RuleImplementationWrappers', 'ActionEncoders', 'DirectoryCreationParameters', 'BuiltinsModuleNames'): e(j, C[t])
            rid = names[bzl[0]] if bzl else 'native'
            g = k('CompiledBzlFileGlobal', rid, cls='S')
            if not G.deps[g]:
                for t in ('StarlarkValueEncoders', 'BuiltinsModuleNames'): e(g, C[t])
                if bzl: e(g, tr(bzl[0]))
            e(j, g)
            cr = fix(k('ConfiguredRule', rid + '|' + c, cls='S')); e(cr, g); e(j, cr)
            for d in deps[i]:
                if fn[d] == 'TOOLCHAIN_RESOLUTION': e(cr, tr(d))
        for d in ct_children(i):
            dl, _ = ctinfo[d]
            v = fix(k('VisibleTarget', frompkg + '>' + dl + '|' + c, cls='S')); e(v, target(dl)); e(j, v)
            e(j, providers(d, c)); ct_key(d)
        return j
    for d in sorted(tcroots):
        dl, _ = ctinfo[d]; tpv = G.idx['TargetProvider|' + dl + '|tc|DeclaredToolchainInfo']; e(tpv, providers(d, 'tc'))
    run()

    # ---- execution (from aquery) ---------------------------------------------------------------------------
    stats = {}
    if aq:
        cfgsum = {c['id']: c['checksum'] for c in aq.get('configuration', [])}
        tgt = {t['id']: t['label'] for t in aq.get('targets', [])}
        pf = {p['id']: p for p in aq.get('pathFragments', [])}
        def path(pid):
            parts = []
            while pid: p = pf[pid]; parts.append(p['label']); pid = p.get('parentId')
            return '/'.join(reversed(parts))
        apath = {a['id']: path(a['pathFragmentId']) for a in aq['artifacts']}
        ds = {d['id']: d for d in aq.get('depSetOfFiles', [])}
        gen = {}; aidx = collections.Counter(); anode = {}; ordc = collections.Counter(); aord = {}
        ae = {}
        for i in byfn['ACTION_EXECUTION']:
            m = P_CT.search(names[i]); x = P_AE.search(names[i])
            if m and x and 'AspectKey' not in names[i]: ae[(m.group(1) if not m.group(1).startswith('//') else m.group(1), m.group(3) or 'null', int(x.group(1)))] = i
        acts = aq['actions']
        for ai, a in enumerate(acts):
            lab = tgt[a['targetId']]; lab = lab if lab.startswith('//') else ('@' + lab if not lab.startswith('@@') else lab)
            key = (lab, cfgsum.get(a.get('configurationId'), 'null'))
            aord[ai] = ordc[key]; ordc[key] += 1   # position among the actions of this configured target: stable across builds
            if a.get('aspectDescriptorIds'): anode[ai] = None
            else: anode[ai] = ae.get(key + (aidx[key],)); aidx[key] += 1
            for o in a['outputIds']: gen[o] = ai
        executed = [ai for ai in range(len(acts)) if anode[ai] is not None] if ae else list(range(len(acts)))
        INTERNAL = {'FileWrite', 'UnresolvedSymlink', 'Symlink', 'RepoMappingManifest', 'SourceSymlinkManifest', 'SymlinkTree', 'RunfilesTree',
                    'ExecutableSymlink', 'TemplateExpand', 'Middleman', 'BuildInfo', 'SolibSymlink', 'ParameterFileWrite', 'CopyFile'}
        stats['aquery_actions'] = len(acts); stats['executed_actions_matched'] = len(executed)
        stats['spawn_actions'] = sum(1 for ai in executed if acts[ai]['mnemonic'] not in INTERNAL)
        def owner_ct(ai):
            a = acts[ai]; lab = tgt[a['targetId']]; lab = lab if lab.startswith('//') else ('@' + lab if not lab.startswith('@@') else lab)
            x = nid.get('CONFIGURED_TARGET:ConfiguredTargetKey{label=%s, config=BuildConfigurationKey[%s]}' % (lab, cfgsum.get(a.get('configurationId'))))
            return ct_fill(x) if x is not None else None
        def src_artifact(aid):
            p = apath[aid]
            if p.startswith('external/'): r, _, rel = p[9:].partition('/')
            else: r, rel = '', p
            x = nid.get('FILE:[%s]/[%s]' % ('', ''))  # placeholder, FILE lookup below
            return source_tree(r, rel, src=fileidx.get((r, rel), ()))
        fileidx = {}
        for i in byfn['FILE']:
            r, rel = file_node(i)
            if r is not None: fileidx[(r, rel)] = [i] + [d for d in deps[i] if fn[d] == 'FILE_STATE']
        tar = {}
        def action_result(ai):
            if ai in tar: return tar[ai]
            a = acts[ai]; ident = '%s|%s|%d' % (tgt[a['targetId']], cfgsum.get(a.get('configurationId'), 'null')[:12], aord[ai])
            node = [anode[ai]] if anode.get(ai) is not None else []
            ta = fix(k('TargetAction', ident, src=node)); e(ta, owner_ct(ai))
            cmd = fix(k('TargetActionCommand', ident, src=node)); e(cmd, ta)
            ir = fix(k('TargetActionInputRoot', ident, derived=True)); e(ir, ta)
            r = fix(k('TargetActionResult', ident, src=node, derived=ASSUME_OUT and not node)); tar[ai] = r
            sa = k('SuccessfulActionResult', ident, derived=True); ar = fix(k('ActionResult', ident, derived=True)); raw = fix(k('RawActionResult', ident, derived=True))
            e(raw, ir); e(ar, raw); e(sa, ar)   # raw->ir is not a Bonanza edge; it carries "inputs changed" and is removed on output
            G.fake = getattr(G, 'fake', set()); G.fake.add((raw, ir))
            for x in (ta, cmd, ir, sa): e(r, x)
            for did in a.get('inputDepSetIds', []): add_set(ir, did)
            return r
        frm = {}
        def file_root(aid):
            if aid not in gen: return src_artifact(aid)
            if aid in frm: return frm[aid]
            ai = gen[aid]; a = acts[ai]
            node = [anode[ai]] if anode.get(ai) is not None else []
            fr = fix(k('FileRoot', apath[aid], src=node, derived=ASSUME_OUT and not node)); frm[aid] = fr
            to = fix(k('TargetOutput', apath[aid], src=node)); e(to, owner_ct(ai)); e(fr, to)
            if a['mnemonic'] not in INTERNAL: e(fr, action_result(ai))
            else:
                for did in a.get('inputDepSetIds', []): add_set(fr, did)
            return fr
        fsm = {}; dsn = {}
        def dsname(did):   # content name of a file set, so that the key survives renumbering by aquery
            if did not in dsn:
                d = ds[did]
                dsn[did] = hashlib.sha256('\n'.join(sorted(apath[x] for x in d.get('directArtifactIds', [])) + sorted(dsname(t) for t in d.get('transitiveDepSetIds', []))).encode()).hexdigest()[:24]
            return dsn[did]
        def files_root(did):
            if did in fsm: return fsm[did]
            f = fix(k('FilesRoot', dsname(did), derived=True)); fsm[did] = f; d = ds[did]
            for aid in d.get('directArtifactIds', []): e(f, file_root(aid))
            for t in d.get('transitiveDepSetIds', []): add_set(f, t)
            return f
        flatm = {}
        def flat(did):
            if did not in flatm:
                x = set(ds[did].get('directArtifactIds', []))
                for t in ds[did].get('transitiveDepSetIds', []): x |= flat(t)
                flatm[did] = x
            return flatm[did]
        def add_set(parent, did):
            # Bonanza lists an action's inputs directly (recorded: 24 per action) and keeps FilesRoot keys for large sets only
            if len(flat(did)) <= FLATTEN:
                for aid in flat(did): e(parent, file_root(aid))
            else: e(parent, files_root(did))
        sys.setrecursionlimit(1000000)
        topacts = []
        for t in byfn['TARGET_COMPLETION']:
            for d in deps[t]:
                if fn[d] == 'ACTION_EXECUTION': topacts += [ai for ai in executed if anode[ai] == d]
        if not topacts:  # analysis only: the actions of the top-level target
            tl = ctinfo[topct[0]][0]; topacts = [ai for ai in range(len(acts)) if tgt[acts[ai]['targetId']] == tl]
        tc = k('TargetCompletion', 'top', src=byfn['TARGET_COMPLETION']); e(tc, C['StarlarkValueEncoders']); e(tc, C['DirectoryAccessParameters'])
        for ai in topacts:
            for o in acts[ai]['outputIds']: e(tc, file_root(o))
        e(C['BuildResult'], tc)
        run()
    BR = C['BuildResult']
    for t in topct:
        lab = ctinfo[t][0]; v = fix(k('VisibleTarget', '//>' + lab + '|top', cls='S')); e(v, target(lab)); e(BR, v); e(BR, target(lab))
        tp = providers(t, ctinfo[t][1]); pv = k('TargetProvider', lab + '|top', cls='S', derived=True); e(pv, tp)
        e(G.idx.get('TargetCompletion|top', BR), pv)
    run()
    for r in list(repo_kind):
        if kind(r) == 'http': e(C['ModuleRoughBuildList'], http_file('module:' + r.split('+')[0]))
    for mk, i in module_file.items():
        if '@' in mk: e(C['ModuleRoughBuildList'], http_file('modulefile:' + mk, [i]))
    for m in spec_modules: e(module_contents(m), http_file('modulefile:' + next((mk for mk in module_file if mk.split('@')[0] == m), m)))
    return G, C, val, stats

def emit(G, C, val, fn, rec_path, out_path):
    # reachability from BuildResult: Bonanza only records keys that were requested
    root = C['BuildResult']; seen = {root}; st = [root]
    while st:
        x = st.pop()
        for d in G.deps[x]:
            if d not in seen: seen.add(d); st.append(d)
    tails = collections.defaultdict(list); lkt = set()
    if rec_path.endswith('.json'):   # profile written by rec_profile.py instead of the recording itself
        prof = json.load(open(rec_path)); lkt = set(prof['lookup_types'])
        for t, v in prof['tails'].items(): tails[t] = v
    else:
        for line in open(rec_path):
            f = line.split(' ', 5); t = f[1].replace('bonanza.model.analysis.', '').replace('.Key', '')
            tails[t].append(f[4][64:80])
            if f[2] == '1': lkt.add(t)
    H = lambda *parts: hashlib.sha256('\x00'.join(parts).encode()).hexdigest()
    CONTENT_ONLY = ('ACTION_EXECUTION', 'TARGET_COMPLETION')
    def node_digest(s):
        # Content digest from the patched Bazel when present. For every function except action execution the version at
        # which Skyframe last saw the value change is added: many values print too little to show a change, and values
        # without equals() count as changed whenever they are recomputed. Action execution values compare file
        # timestamps, so their version changes when an action reruns with identical outputs; there the digest decides.
        v = val.get(s)
        if not v: return ''
        if 'sha' in v and fn[s] in CONTENT_ONLY: return v['sha']
        return v.get('sha', '') + v.get('changed', '')
    def base(i): return H(*sorted(node_digest(s) for s in G.src[i]))
    order = []; state = {}
    for r in seen:   # post-order
        if r in state: continue
        state[r] = 1; stack = [(r, iter(G.deps[r]))]
        while stack:
            x, it = stack[-1]
            for d in it:
                if d in seen and d not in state: state[d] = 1; stack.append((d, iter(G.deps[d]))); break
            else: order.append(x); stack.pop()
    # source tree: a directory's value is its Merkle tree, so it changes when anything below it changes
    # (Bazel's FILE node of a directory does not)
    kids = collections.defaultdict(list); T = {}
    st_keys = [x for x in order if G.typ[x] == 'SourceTree']
    path = {x: G.name[x].split('|', 1)[1] for x in st_keys}; bypath = {p: x for x, p in path.items()}
    for x, p in path.items():
        r, _, rel = p.partition('//')
        if rel: kids[r + '//' + rel.rpartition('/')[0]].append(p)
    touched = [p for p in bypath if p in TOUCH]
    if TOUCH: print('touched files: %d listed, %d are SourceTree keys of this graph' % (len(TOUCH), len(touched)), file=sys.stderr)
    for p in sorted(bypath, key=lambda p: -len(p)): T[p] = H(base(bypath[p]), TOUCH.get(p, ''), *sorted(T[c] for c in kids[p]))
    V = {}
    for x in order:
        if G.typ[x] == 'SourceTree': V[x] = T[path[x]]
        elif G.typ[x] == 'ModuleWithLocalOverrideRootDirectory': V[x] = T.get(G.name[x].split('|', 1)[1] + '//', '')
        elif G.derived[x]: V[x] = H(base(x), *sorted(V[d] for d in G.deps[x] if d in seen))
        else: V[x] = base(x)
    # the build specification holds every local module's tree
    V[G.idx['Override|']] = H(*sorted(T[p] for p in T if p.endswith('//')))
    fake = getattr(G, 'fake', set())
    kid = lambda i: hashlib.sha256(G.name[i].encode()).hexdigest() + '0000000000000000'
    with open(out_path, 'w') as out:
        for x in sorted(seen):
            t = G.typ[x]; h = H(G.name[x], V[x])
            tl = tails.get(t) or ['a000000000000000']
            fp = h + tl[int(H(SEED, kid(x))[:8], 16) % len(tl)]   # size, height, degree: sampled per type, fixed per key
            d = ','.join(kid(y) for y in sorted(G.deps[x]) if y in seen and (x, y) not in fake)
            out.write('%s bonanza.model.analysis.%s.Key %d %d %s%s\n' % (kid(x), t, 1 if t in lkt else 0, 1 if t == 'Override' else 0, fp, (' ' + d) if d else ''))
    if NAMES:   # key id -> readable name, for per-commit changed-key sets
        with gzip.open(NAMES, 'wt') as out:
            for x in sorted(seen): out.write(kid(x) + '\t' + G.name[x] + '\n')
    return seen, V

if __name__ == '__main__':
    ROOT_READS = '--precise-root-reads' not in sys.argv
    TOP = next((x.split('=', 1)[1] for x in sys.argv if x.startswith('--top=')), None)
    ASSUME_OUT = '--assume-outputs-change' in sys.argv
    NAMES = next((x.split('=', 1)[1] for x in sys.argv if x.startswith('--names=')), None)
    for x in sys.argv:
        if x.startswith('--touch='):
            f, _, salt = x.split('=', 1)[1].partition(':')
            for l in open(f):
                l = l.strip()
                if l:
                    l, _, s1 = l.partition('\t')   # optional per-file salt (e.g. the commit that last touched it)
                    TOUCH[l if '//' in l else '//' + l] = 'touch:' + (s1 or salt or 'x')
    WORKSPACE = next((x.split('=', 1)[1] for x in sys.argv if x.startswith('--workspace=')), WORKSPACE)
    SEED = next((x.split('=')[1] for x in sys.argv if x.startswith('--seed=')), '0')
    a = [x for x in sys.argv[1:] if not x.startswith('--')]
    rep = sys.argv[sys.argv.index('--report') + 1] if '--report' in sys.argv else None
    if rep: a = [x for x in a if x != rep]
    sky = pickle.load(gzip.open(a[0]))   # our own file, written by parse_dump.py
    aq = json.load(gzip.open(a[1])) if a[1] != '-' else None
    sys.path.insert(0, '/home/user/bench92/refgraphs'); import graphstats
    rec_stats = json.load(open(a[2])) if a[2].endswith('.json') else graphstats.stats(graphstats.load(a[2]))
    sys.setrecursionlimit(1000000)
    G, C, val, stats = translate(sky, aq, rec_stats)
    seen, V = emit(G, C, val, sky['fn'], a[2], a[3])
    cls = collections.defaultdict(collections.Counter)
    for x in seen: cls[G.typ[x]][G.cls[x]] += 1
    stats.update(keys_built=len(G.typ), keys_reachable=len(seen), classes={t: dict(c) for t, c in cls.items()},
                 value_info=('sha' if any('sha' in v for v in val.values()) else 'version' if val else 'none'))
    if rep: json.dump(stats, open(rep, 'w'), indent=1)
    print({k: v for k, v in stats.items() if k != 'classes'})
