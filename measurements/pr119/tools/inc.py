#!/usr/bin/env python3
"""inc.py <incarnation|burst>: per-run view of the restart scenarios."""
import glob, json, re, sys, collections
sc=sys.argv[1]
for f in sorted(glob.glob(f"/home/user/bench/results/{sc}-*/result.json"), key=lambda f:(int(f.split('-')[-1].split('/')[0]),f)):
    r=json.load(open(f)); k=r["killed_at"]
    st=r["steps"]; att=[s for s in st if s["start"]>k]
    ok=att[-1] if att else None
    ev=r["events"]
    inv=[e for e in ev if "InvalidateLeases" in e[1]]
    c=lambda p:sum(p in e[1] for e in ev)
    print(r["label"],r["run"],"shard",r["shard"],"delay",round(r["delay"],1),"failed",sum(s["rc"]!=0 for s in att),
      "last_start+%.1f"%(ok["start"]-k if ok else -1),"rec",r.get("recovery") and round(r["recovery"],1),
      "inv",[(e[0]) for e in inv],"rej",c("RenewRejectedIncomplete"),c("RenewRejectedMissing"),"retry",c("RenewRetry"))
