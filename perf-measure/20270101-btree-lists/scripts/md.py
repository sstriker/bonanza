import re,sys
# markdown tables from tables2.txt: median [range], and difference vs M with CI
sec=None;T={}
for l in open('/home/user/bench/tables2.txt'):
    m=re.match(r'== ([^:]+):',l)
    if m: sec=m[1]; continue
    if l.startswith('B83 - B'): break
    m=re.match(r'(\S+ \S+)\s+(M2?|B|B83)\s*n=(\d+)\s+([\d.]+) \[([\d.]+)-([\d.]+)\]\s*(.*)$',l)
    if m and sec: T[sec,m[1],m[2]]=(float(m[4]),m[5],m[6],m[7].split(' | ')[0])
for s in ('wall s','server-side wall s','builder CPU s','peak RSS MB'):
    print(f'\n**{s}**\n\n| scenario | M | M2 - M (A/A) | B | B - M | B83 | B83 - M |\n|---|---|---|---|---|---|---|')
    f=(lambda t:f'{t[0]:.0f} [{float(t[1]):.0f}-{float(t[2]):.0f}]') if 'RSS' in s else (lambda t:f'{t[0]:.2f} [{t[1]}-{t[2]}]')
    for k in dict.fromkeys(k for q,k,v in T if q==s):
        g=lambda v:T[s,k,v]; n=k.replace('stress ','').replace('_',' ')
        d=lambda v:re.sub(r'([+-])(\d+\.\d+)(?=[ ,)])',lambda m:m[1]+'%.0f'%float(m[2]),g(v)[3]) if 'RSS' in s else g(v)[3]
        fix=lambda x:x.replace(',',' to ')
        print('| '+' | '.join([n,f(g('M')),fix(d('M2')),f(g('B')),fix(d('B')),f(g('B83')),fix(d('B83'))])+' |')
