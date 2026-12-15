#!/usr/bin/env python3
"""MEASUREMENT ONLY. compare.py <bonanza output> <bazel output> [--set]: compare the lines of a Bonanza and a
Bazel query output after making labels canonical. Without --set, the order must be equal as well."""
import re, sys

ROOT = '@@com_github_buildbarn_bb_storage+'


def canon(s):
    # Bonanza names repos of module extensions with a hash of the extension (gazelle++uqlklj+go_deps+x);
    # Bazel 9 does not (gazelle++go_deps+x).
    s = re.sub(r'\+\+[a-z2-7]{6}\+', '++', s.strip())
    # Bazel names some built-in modules' repos without the trailing "+", and the repos of the root module's
    # extensions "+<extension>+<name>".
    s = re.sub(r'^@@(bazel_tools|platforms|local_config_platform)//', r'@@\1+//', s)
    # Repos of the root module's use_repo_rule(): Bazel "@@+<rule>+<name>", Bonanza "@@<root>+++<name>".
    s = re.sub(r'^@@\+[^+/]+\+', ROOT + '++', s)
    s = re.sub(r'^@@([^+/]*)\+\+(http_archive|http_file|git_repository|local_repository)\+', r'@@\1+++', s)
    if '--ignore-command-line-options' in sys.argv and '//command_line_option:' in s:
        return None
    if s.startswith('//'):
        s = ROOT + s
    elif s.startswith('@@//'):
        s = ROOT + s[2:]
    repo, _, rest = s.partition('//')
    if ':' not in rest:
        name = rest.rsplit('/', 1)[-1] if rest else repo.strip('@').rstrip('+').rsplit('+', 1)[-1]
        s = f'{repo}//{rest}:{name}'
    return s


def load(p):
    return [c for c in (canon(l) for l in open(p) if l.strip()) if c is not None]


a, b = load(sys.argv[1]), load(sys.argv[2])
if '--set' in sys.argv:
    sa, sb = set(a), set(b)
    print(f'bonanza {len(sa)} bazel {len(sb)} only-bonanza {len(sa - sb)} only-bazel {len(sb - sa)}',
          'EQUAL' if sa == sb else 'DIFFERENT')
    for x in sorted(sa - sb)[:10]: print('  only bonanza:', x)
    for x in sorted(sb - sa)[:10]: print('  only bazel:', x)
else:
    if a == b:
        print(f'{len(a)} lines, EQUAL (in order)')
    else:
        i = next((i for i, (x, y) in enumerate(zip(a, b)) if x != y), min(len(a), len(b)))
        print(f'bonanza {len(a)} bazel {len(b)} lines, DIFFERENT at line {i + 1}; sets',
              'equal' if set(a) == set(b) else 'differ')
        for j in range(max(0, i - 2), min(i + 3, max(len(a), len(b)))):
            print(f'  {j + 1}: {a[j] if j < len(a) else "-":70} {b[j] if j < len(b) else "-"}')
