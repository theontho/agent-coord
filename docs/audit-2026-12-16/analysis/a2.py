import sys,json,collections,statistics as st,math
import os
D=os.environ.get('AC_AUDIT_DATA','data')  # one folder per host: mac, big, small
G=2**30
def q(v,p):
    v=sorted(v); return v[min(len(v)-1,int(p*len(v)))] if v else float('nan')
HOSTS={'mac':(10,28.0),'big':(12,58.7),'small':(8,26.7)}
for h,(C,M) in HOSTS.items():
    J=[]
    for l in open(f'{D}/{h}/jobs.jsonl'):
        try:d=json.loads(l)
        except:continue
        if d.get('hold') or d.get('rs') or d.get('lb','').startswith('watch:'):continue
        J.append(d)
    days=(max(d['t'] for d in J)-min(d['t'] for d in J))/86400
    print(f'\n===== {h}: {len(J)} jobs over {days:.1f} days')
    cg=[d for d in J if 'cu' in d and d.get('r',0)>0]
    cpu=lambda d:d.get('cu',0)+d.get('cs',0)
    res=sum(d['c']*d['r'] for d in cg)/3600; used=sum(cpu(d) for d in cg)/3600
    print(f'CPU: reserved {res:.0f} core-h, used {used:.0f} core-h = {100*used/res:.0f}% of reservation; machine capacity over span {C*days*24:.0f} core-h -> leased work used {100*used/(C*days*24):.0f}% of machine')
    mres=sum(d['m']/G*d['r'] for d in J if d.get('mu'))/3600; mpk=sum(d['mu']/G*d['r'] for d in J if d.get('mu'))/3600
    print(f'MEM: reserved {mres:.0f} GiB-h, peak-held {mpk:.0f} GiB-h = {100*mpk/mres:.0f}%')
    ar=[cpu(d)/d['r']/d['c'] for d in cg if d['r']>=30 and d['c']]
    pk=[d['cps']/d['c'] for d in cg if d.get('cps') is not None and d['r']>=30 and d['c']]
    print(f'jobs>=30s: avg-cores/request median {st.median(ar):.2f} p90 {q(ar,.9):.2f}; peak/request median {st.median(pk):.2f}; share with avg<50% of request: {100*sum(x<.5 for x in ar)/len(ar):.0f}%; with avg<25%: {100*sum(x<.25 for x in ar)/len(ar):.0f}%')
    sh=[d for d in cg if d['r']<30]
    if sh: print(f'jobs<30s: n={len(sh)} avg-cores/request median {st.median([cpu(d)/d["r"]/d["c"] for d in sh]):.2f}; avg cores median {st.median([cpu(d)/d["r"] for d in sh]):.2f} (stored by the learner at full request)')
    mrr=[d['mu']/d['m'] for d in J if d.get('mu') and d.get('m')]
    print(f'mem peak/request: median {st.median(mrr):.2f} p90 {q(mrr,.9):.2f} p99 {q(mrr,.99):.2f}; >1.0: {sum(x>1 for x in mrr)}; oom_kill jobs {sum(1 for d in J if d.get("ok"))}; mem-related why {collections.Counter(d.get("why") for d in J if d.get("why")).most_common(5)}')
    # PSI
    P=[(d['ps']['c'][0],d) for d in J if d.get('ps') and d['ps'].get('c') and d['r']>=30]
    if P:
        ps=[p for p,_ in P]
        print(f'CPU pressure (job cgroup, some avg%) for jobs>=30s: median {st.median(ps):.0f} p75 {q(ps,.75):.0f} p90 {q(ps,.9):.0f}; share >25%: {100*sum(p>25 for p in ps)/len(ps):.0f}% >50%: {100*sum(p>50 for p in ps)/len(ps):.0f}%')
        for lo,hi in [(0,5),(5,25),(25,50),(50,101)]:
            b=[d for p,d in P if lo<=p<hi and 'x' in d]
            if b: print(f'   psi {lo:3d}-{hi:3d}: n={len(b):5d} fail {100*sum(1 for d in b if d["x"]!=0)/len(b):4.0f}%  avg/request {st.median([cpu(d)/d["r"]/d["c"] for d in b if "cu" in d] or [0]):.2f}  peak/request {st.median([d["cps"]/d["c"] for d in b if d.get("cps") is not None] or [0]):.2f}')
        mp=[d['ps']['m'][0] for _,d in P if d['ps'].get('m')]
        print(f'   mem pressure some: p90 {q(mp,.9):.1f} p99 {q(mp,.99):.1f}; io some p90 {q([d["ps"]["i"][0] for _,d in P if d["ps"].get("i")],.9):.1f}')
    # slowdown vs psi within label
    by=collections.defaultdict(list)
    for p,d in P:
        if d.get('x')==0: by[d['lb']].append((p,d['r'],cpu(d)))
    lo=[];hi=[];n=0
    for lb,v in by.items():
        if len(v)<10:continue
        v.sort(); k=len(v)//3
        a=st.median([r for _,r,_ in v[:k]]);b=st.median([r for _,r,_ in v[-k:]])
        ca=st.median([c for _,_,c in v[:k]]);cb=st.median([c for _,_,c in v[-k:]])
        pa=st.median([p for p,_,_ in v[:k]]);pb=st.median([p for p,_,_ in v[-k:]])
        if a>0 and ca>0: lo.append((b/a,cb/ca,pa,pb,len(v),lb));n+=len(v)
    if lo:
        print(f'   same-label slowdown, highest-pressure third vs lowest third ({len(lo)} labels, {n} runs): wall-time ratio median {st.median([x[0] for x in lo]):.2f}; CPU-seconds ratio median {st.median([x[1] for x in lo]):.2f}; psi {st.median([x[2] for x in lo]):.0f}% -> {st.median([x[3] for x in lo]):.0f}%')
    wk=collections.Counter();wh=collections.Counter()
    for d in J:
        if d.get('w',0)>5: wk[d.get('wk','?')]+=1; wh[d.get('wk','?')]+=d['w']/3600
    print('wait kinds (jobs, hours):',[(k,v,round(wh[k])) for k,v in wk.most_common(8)])
