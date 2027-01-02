import sys
H="wl step lab rep rc wall bcpu ocpu rss heap live created computed calls completed uploads pkunev pkawait pklist paused outcome".split()
R=[H]+[l.rstrip('\n').split('\t') for l in open(sys.argv[1])]
for r in R:
    r=r[:20]+[r[20].replace('SHA256=','')[:8]]; print(' '.join(x.rjust(9 if i>4 else 5) for i,x in enumerate(r)))
