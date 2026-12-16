import sys;sys.path.insert(0,'.')
from load import *
import re,statistics as st,json,time
def q(v,p):
    v=sorted(v); return v[min(len(v)-1,int(p*len(v)))] if v else float('nan')
for h,(C,M) in HOSTS.items():
    jobs={}
    for l in open(f'{D}/{h}/jobs.jsonl'):
        try:d=json.loads(l)
        except:continue
        jobs[d['id']]=d
    first={};E=list(events(h))
    for d in E:
        if d['event']=='waiting' and d['id'] not in first:
            m=re.match(r'([\d.]+) of [\d.]+ cores free',d.get('reason',''))
            if m: first[d['id']]=(float(m.group(1)),d)
    cat=collections.Counter();hrs=collections.Counter();n=0
    for i,(F,w) in first.items():
        j=jobs.get(i)
        if not j or j.get('r',0)<=0 or 'cu' not in j: continue
        A=(j['cu']+j.get('cs',0))/j['r']; P=j.get('cps'); P=min(P,j['c']) if P else A
        short=j['r']<30
        k='fits by measured peak' if F>=max(P,0.5) else ('fits by average use only' if F>=A else 'no room even at real use')
        cat[k]+=1;hrs[k]+=j.get('w',0)/3600;n+=1
    print(f'\n===== {h}: {n} cores-waits joined to telemetry')
    for k in cat: print(f'  {k:28s} {cat[k]:5d} jobs ({100*cat[k]/n:3.0f}%)  {hrs[k]:6.1f} wait-h ({100*hrs[k]/sum(hrs.values()):3.0f}%)')
    # elastic vs fixed, last 10 days
    tcut=max(d['time'] for d in E)-10*86400
    for name,sel in [('elastic',lambda d:d.get('max_cores')),('fixed',lambda d:not d.get('max_cores'))]:
        S=[d for d in E if d['event']=='ended' and d['time']>tcut and not d.get('held') and sel(d) and not d.get('io') and not d.get('exclusive')]
        if len(S)>30:
            w=[d.get('wait',0) for d in S]
            print(f'  last 10d {name}: n={len(S)} waited>5s {100*sum(x>5 for x in w)/len(S):.0f}% mean wait {sum(w)/len(S):.0f}s p90 {q(w,.9):.0f}s; run median {st.median([d.get("run",0) for d in S]):.0f}s; requested cores median {st.median([d["cores"] for d in S])}; min/max median {st.median([d.get("min_cores",0) for d in S])}/{st.median([d.get("max_cores",0) for d in S])}')
    # max-wait cancellations
    mw=[d for d in E if d['event']=='cancelled' and (d.get('why')=='max-wait')]
    if mw:
        wk=collections.Counter(time.strftime('%m-%d',time.gmtime(1794009600+int((d['time']-1794009600)//(7*86400))*7*86400)) for d in mw)
        print(f'  max-wait give-ups: {len(mw)}; by week {sorted(wk.items())}; waited median {st.median([d.get("waited",0) for d in mw]):.0f}s; cores median {st.median([d.get("cores",0) for d in mw])}; top labels {collections.Counter(re.sub(r"[0-9a-f]{6,}|\d+","N",d.get("label","")) for d in mw).most_common(4)}')
    oth=collections.Counter(d['event'] for d in E if d['event'] in('frozen','thawed','unfair','resized','restarting','command-memory-limit','overrun'))
    print('  other events:',dict(oth))
    al=collections.Counter((d.get('kind'),) for d in E if d['event']=='alert'); print('  alerts:',dict(al))
    # learned.json
    L=json.load(open(f'{D}/{h}/learned.json'))
    ks=[k for k in L['keys'] if k.get('any')]
    nc=[len(k.get('cpu',[])) for k in ks]; nm=[len(k.get('mem',[])) for k in ks]
    print(f'  learned labels: {len(ks)}; with >=5 cpu samples: {sum(x>=5 for x in nc)} ({100*sum(x>=5 for x in nc)/len(ks):.0f}%); >=3 mem samples: {sum(x>=3 for x in nm)} ({100*sum(x>=3 for x in nm)/len(ks):.0f}%)')
    # share of jobs (last 10d) whose label had >=5 prior successful runs
    cnt=collections.Counter();hit=tot=0
    for d in E:
        if d['event']=='started' and d['time']>tcut: tot+=1; hit+=cnt[d.get('label')]>=5
        if d['event']=='ended' and d.get('code')==0: cnt[d.get('label')]+=1
    print(f'  last 10d: {100*hit/max(1,tot):.0f}% of {tot} starts had a label with >=5 earlier successful runs')
    # messages
    c=collections.Counter();n=0
    for l in open(f'{D}/{h}/messages.jsonl'):
        try:d=json.loads(l)
        except:continue
        n+=1
        t=d.get('text','')
        k=('svc: ' if d.get('from')=='agent-coord' else 'agent: ')+re.sub(r'\s+',' ',re.sub(r'L?\d+(\.\d+)?[GMs]?|[0-9a-f]{7,}','N',t))[:46] if d.get('from')=='agent-coord' else 'agent-to-agent'
        if d.get('from')=='agent-coord':
            for key in ['has waited','needs','throttling','is using','was shr','stopped','killed','paused','penalt','frozen','over','FYI']:
                if key in t: k='svc: '+key;break
        c[k]+=1
    print(f'  messages kept: {n}:',c.most_common(9))
