import json,collections,statistics as st
import os
D=os.environ.get('AC_AUDIT_DATA','data')  # one folder per host: mac, big, small
def q(v,p):
    v=sorted(v); return v[min(len(v)-1,int(p*len(v)))] if v else float('nan')
HOSTS={'mac':(10,28.0),'big':(12,58.7),'small':(8,26.7)}
G=2**30
for h,(C,M) in HOSTS.items():
    J=[]
    for l in open(f'{D}/{h}/jobs.jsonl'):
        try:d=json.loads(l)
        except:continue
        if d.get('lb','').startswith('watch:'):continue
        J.append(d)
    t0=min(d['t']-d.get('r',0)-d.get('w',0) for d in J);t1=max(d['t'] for d in J)
    n=int((t1-t0)//60)+2
    used=[0.0]*n;res=[0.0]*n;wait=[0]*n;waitc=[0]*n;mres=[0.0]*n;mpk=[0.0]*n;run=[0]*n;waitcores=[0.0]*n
    def add(arr,a,b,v):
        i0=int((a-t0)//60);i1=int((b-t0)//60)
        for i in range(max(0,i0),min(n,i1+1)):
            lo=max(a,t0+i*60);hi=min(b,t0+(i+1)*60)
            if hi>lo: arr[i]+=v*(hi-lo)/60
    for d in J:
        e=d['t'];s=e-d.get('r',0);w0=s-d.get('w',0)
        cpu=(d.get('cu',0)+d.get('cs',0))
        hold=d.get('hold') or d.get('rs')
        if d.get('r',0)>0:
            add(used,s,e,cpu/d['r']); add(res,s,e,d['c']); add(mres,s,e,d['m']/G); add(mpk,s,e,d.get('mu',0)/G); add(run,s,e,1)
        if d.get('w',0)>5:
            add(wait,w0,s,1)
            if d.get('wk')=='cores': add(waitc,w0,s,1); add(waitcores,w0,s,d['c'])
    idx=[i for i in range(n) if waitc[i]>=0.5]
    print(f'\n===== {h} C={C}: {n/1440:.1f} days; minutes with >=1 job waiting for cores: {len(idx)} ({100*len(idx)/n:.0f}% of time, {len(idx)/60:.0f} h)')
    if not idx: continue
    U=[used[i] for i in idx];R=[res[i] for i in idx]
    print(f' during those minutes: leased CPU actually used: median {st.median(U):.1f} cores, p90 {q(U,.9):.1f}; reserved cores: median {st.median(R):.1f}, p90 {q(R,.9):.1f}; jobs waiting median {st.median([wait[i] for i in idx]):.0f} p90 {q([wait[i] for i in idx],.9):.0f}; running leases median {st.median([run[i] for i in idx]):.0f}')
    for thr in (0.5,0.75,0.9):
        k=sum(1 for i in idx if used[i]<thr*C)
        print(f'   leased use < {int(thr*100)}% of machine in {100*k/len(idx):.0f}% of cores-wait minutes')
    print(f' all time: leased used mean {sum(used)/n:.1f} cores; reserved mean {sum(res)/n:.1f}; minutes with reserved>C: {100*sum(1 for x in res if x>C)/n:.0f}%; used>0.9C: {100*sum(1 for x in used if x>.9*C)/n:.1f}%')
    idxm=[i for i in range(n) if wait[i]>=0.5]
    print(f' mem during any-wait minutes: reserved median {st.median([mres[i] for i in idxm]):.0f}G of {M}, peak-held median {st.median([mpk[i] for i in idxm]):.0f}G')
    # hour of day pattern of waits
    hod=collections.Counter()
    for i in idx: hod[int(((t0+i*60)%86400)//3600)]+=1
    print(' cores-wait minutes by UTC hour:',[hod[k] for k in range(24)])
