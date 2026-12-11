#!/usr/bin/env python3
"""override_zip.py <out dir> <source.json URL> <rebuilt archive>
GitHub .zip archives cannot be rebuilt byte for byte from git, so Bazel rejects them by checksum. This builds the
repository as Bazel would (strip_prefix, registry patches, overlay files) from the archive that ghfetch.py made from
the pinned upstream commit, for use with --override_repository=<canonical name>=<out dir>. The repository is then a
local override, not a download: Skyframe has no download/extract work for it, the rest of the graph is unchanged."""
import sys, os, json, urllib.request, zipfile, subprocess, shutil
out, sj, arch = sys.argv[1:4]
s = json.load(urllib.request.urlopen(sj)); base = sj.rsplit('/', 1)[0]
shutil.rmtree(out, ignore_errors=True); tmp = out + '.tmp'; shutil.rmtree(tmp, ignore_errors=True)
zipfile.ZipFile(arch).extractall(tmp)
shutil.move(os.path.join(tmp, s.get('strip_prefix', '')), out); shutil.rmtree(tmp, ignore_errors=True)
for p in s.get('patches', {}):
    data = urllib.request.urlopen(f'{base}/patches/{p}').read()
    subprocess.run(['patch', '-s', f'-p{s.get("patch_strip", 0)}', '-d', out], input=data, check=True)
for p in s.get('overlay', {}):
    os.makedirs(os.path.dirname(os.path.join(out, p)) or out, exist_ok=True)
    open(os.path.join(out, p), 'wb').write(urllib.request.urlopen(f'{base}/overlay/{p}').read())
open(os.path.join(out, 'MODULE.bazel'), 'wb').write(urllib.request.urlopen(f'{base}/MODULE.bazel').read())
open(os.path.join(out, 'REPO.bazel'), 'a').close()
print('built', out)
