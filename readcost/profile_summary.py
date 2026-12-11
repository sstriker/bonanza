#!/usr/bin/env python3
# profile_summary.py <prof dir>: per-step deltas of the counters that decide the lease-renewal question.
import sys, re, os
d=sys.argv[1]
def load(p):
    m={}
    if os.path.exists(p):
        for l in open(p):
            if l.startswith('#'): continue
            k,_,v=l.rpartition(' ')
            try: m[k]=float(v)
            except ValueError: pass
    return m
def tot(m,pat): return sum(v for k,v in m.items() if re.search(pat,k))
names=['builder','frontend','shard0','shard1','shard2','shard3']
rows=[('builder  ResolveTag calls',['builder'],r'^grpc_client_handled_total\{.*ResolveTag'),
      ('frontend ResolveTag->shard',['frontend'],r'^grpc_client_handled_total\{.*ResolveTag'),
      ('frontend UpdateTag->shard',['frontend'],r'^grpc_client_handled_total\{.*UpdateTag'),
      ('frontend object Check',['frontend'],r'^bonanza_object_uploader_duration_seconds_count\{.*operation="Check"'),
      ('shards TagsMap put Updated',names[2:],r'^buildbarn_lossymap_hash_map_put_iterations_count\{name="TagsMap",outcome="Updated"'),
      ('shards TagsMap put IgnoredOlder',names[2:],r'^buildbarn_lossymap_hash_map_put_iterations_count\{name="TagsMap",outcome="IgnoredOlder"'),
      ('shards TagsMap put Inserted',names[2:],r'^buildbarn_lossymap_hash_map_put_iterations_count\{name="TagsMap",outcome="Inserted"'),
      ('shards TagsMap get attempts',names[2:],r'^buildbarn_lossymap_hash_map_get_attempts_sum\{name="TagsMap"'),
      ('builder tag cache hits',['builder'],r'^bonanza_tag_caching_resolver_resolves_total\{result="Hit"'),
      ('builder tag cache misses',['builder'],r'^bonanza_tag_caching_resolver_resolves_total\{result="(Miss|Expired)"'),
      ('builder tag cache bypassed',['builder'],r'^bonanza_tag_caching_resolver_resolves_total\{result="Bypassed"'),
      ('builder background re-resolves',['builder'],r'^bonanza_tag_caching_resolver_background_resolves_total'),
      ('builder bg re-resolves evicted',['builder'],r'^bonanza_tag_caching_resolver_background_resolves_total\{result="Evicted"'),
      ('builder bg re-resolves changed',['builder'],r'^bonanza_tag_caching_resolver_background_resolves_total\{result="Changed"'),
      ('builder tag cache entries dropped',['builder'],r'^bonanza_tag_caching_resolver_entries_dropped_total'),
      ('builder ResolveTags stream ops',['builder'],r'^bonanza_tag_grpc_stream_operations_sent_total\{method="ResolveTags"'),
      ('builder ResolveTags stream msgs',['builder'],r'^bonanza_tag_grpc_stream_messages_sent_total\{method="ResolveTags"'),
      ('frontend ResolveTags stream ops',['frontend'],r'^bonanza_tag_grpc_stream_operations_sent_total\{method="ResolveTags"'),
      ('frontend ResolveTags stream msgs',['frontend'],r'^bonanza_tag_grpc_stream_messages_sent_total\{method="ResolveTags"'),
      ('frontend UpdateTags stream ops',['frontend'],r'^bonanza_tag_grpc_stream_operations_sent_total\{method="UpdateTags"'),
      ('frontend UpdateTags stream msgs',['frontend'],r'^bonanza_tag_grpc_stream_messages_sent_total\{method="UpdateTags"'),
      ('cpu s builder',['builder'],r'^process_cpu_seconds_total'),('cpu s frontend',['frontend'],r'^process_cpu_seconds_total'),
      ('cpu s shards',names[2:],r'^process_cpu_seconds_total')]
print('%-34s'%'counter'+''.join('%12s'%s for s in ('cold','edit1','edit2','noop')))
for label,procs,pat in rows:
    out=[]
    for step in ('cold','edit1','edit2','noop'):
        out.append(sum(tot(load(f'{d}/metrics_after_{step}_{p}.txt'),pat)-tot(load(f'{d}/metrics_before_{step}_{p}.txt'),pat) for p in procs))
    print('%-34s'%label+''.join('%12.0f'%v for v in out))
print("\nIf 'IgnoredOlder' in the no-op is close to 'frontend UpdateTag->shard', renewed leases of tags are not stored (read-cost.md, finding A).")
