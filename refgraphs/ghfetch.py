#!/usr/bin/env python3
"""ghfetch.py <distdir root> <bazel log>... | --url <url>...
Rebuild github.com archive downloads that the network refuses (HTTP 403 on github.com/<o>/<r>/archive/... and
codeload.github.com) from a git clone of the same ref, byte for byte: `git archive --format=tar --prefix=<r>-<ref>/
<commit> | gzip -n` reproduces GitHub's .tar.gz (checked against BCR integrity values; .zip uses git's own zip writer
and is not guaranteed). Each archive goes to <root>/<owner>__<repo>__<ref>/<basename>, so equal basenames from
different repositories do not collide; pass every subdirectory as a --distdir (see distdir_flags below).
Prints one line per URL: ok / fail and the sha256 (hex and SRI) of what was built.
"""
import sys, os, re, subprocess, hashlib, base64, glob, tempfile, shutil
root = os.path.abspath(sys.argv[1])
urls = []
if '--url' in sys.argv: urls = sys.argv[sys.argv.index('--url') + 1:]
else:
    for lf in sys.argv[2:]:
        for l in open(lf, errors='replace'):
            for m in re.finditer(r'Error downloading \[([^\]]+)\][^\n]*?(403|Forbidden)', l):
                urls += [u.strip() for u in m.group(1).split(',')]
P = re.compile(r'https://(?:github\.com/([^/]+)/([^/]+)/archive/(?:refs/(?:tags|heads)/)?(.+)\.(tar\.gz|zip)|codeload\.github\.com/([^/]+)/([^/]+)/(tar\.gz|zip)/(?:refs/(?:tags|heads)/)?(.+))$')
seen = set()
for u in urls:
    if u in seen: continue
    seen.add(u); m = P.match(u)
    if not m: print('skip (not a github archive)', u); continue
    if m.group(1): o, r, ref, fmt = m.group(1), m.group(2), m.group(3), m.group(4)
    else: o, r, fmt, ref = m.group(5), m.group(6), m.group(7), m.group(8)
    d = os.path.join(root, f'{o}__{r}__{ref.replace("/", "_")}'); os.makedirs(d, exist_ok=True)
    out = os.path.join(d, os.path.basename(u))
    if os.path.exists(out) and os.path.getsize(out) > 0: print('have', u); continue
    tmp = tempfile.mkdtemp(dir=root)
    try:
        g = lambda *a: subprocess.run(['git', '-C', tmp] + list(a), capture_output=True, text=True)
        g('init', '-q'); g('remote', 'add', 'origin', f'https://github.com/{o}/{r}.git')
        short = re.fullmatch(r'[0-9a-f]{7,39}', ref) is not None
        if short:   # abbreviated commit: needs history to resolve; GitHub names the root <repo>-<full sha>
            rr = g('fetch', '-q', '--filter=blob:none', 'origin')
            full = g('rev-parse', '--verify', '-q', ref + '^{commit}').stdout.strip()
            if rr.returncode or not full: print('fail resolve', u); continue
            ref_full = full
        else:
            rr = g('fetch', '-q', '--depth', '1', 'origin', ref if re.fullmatch(r'[0-9a-f]{40}', ref) else f'refs/tags/{ref}:refs/tags/{ref}')
            if rr.returncode: rr = g('fetch', '-q', '--depth', '1', 'origin', ref)
        if rr.returncode: print('fail fetch', u, rr.stderr.strip()[-200:]); continue
        commit = ref_full if short else (g('rev-parse', 'FETCH_HEAD^{commit}' if not re.fullmatch(r'[0-9a-f]{40}', ref) else ref).stdout.strip() or g('rev-parse', 'FETCH_HEAD').stdout.strip())
        if not short and not re.fullmatch(r'[0-9a-f]{40}', ref):
            c2 = g('rev-parse', f'refs/tags/{ref}^{{commit}}').stdout.strip()
            commit = c2 or commit
        pref = commit if short else ref[1:] if re.match(r'v\d', ref) else ref
        pref = f'{r}-{pref}/'
        if fmt == 'zip':
            data = subprocess.run(['git', '-C', tmp, 'archive', '--format=zip', '--prefix=' + pref, commit], capture_output=True).stdout
        else:
            a = subprocess.Popen(['git', '-C', tmp, 'archive', '--format=tar', '--prefix=' + pref, commit], stdout=subprocess.PIPE)
            data = subprocess.run(['gzip', '-n'], stdin=a.stdout, capture_output=True).stdout; a.wait()
        if not data: print('fail archive', u); continue
        open(out, 'wb').write(data); h = hashlib.sha256(data)
        print('ok', u, h.hexdigest(), 'sha256-' + base64.b64encode(h.digest()).decode())
    finally: shutil.rmtree(tmp, ignore_errors=True)

def distdir_flags(root):
    return ' '.join('--distdir=' + p for p in sorted(glob.glob(os.path.join(root, '*__*'))))
open(os.path.join(root, 'distdir.bazelrc'), 'w').write('common ' + distdir_flags(root) + '\n')
