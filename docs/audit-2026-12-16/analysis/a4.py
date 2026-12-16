import sys;sys.path.insert(0,'.')
from load import *
import re,statistics as st,bisect,json
def q(v,p):
    v=sorted(v); return v[min(len(v)-1,int(p*len(v)))] if v else float('nan')
for h,(C,M) in HOSTS.items():
    J=[]
    for l in open(f'{D}/{h}/jobs.jsonl'):
        try:d=json.loads(l)
        except:continue
        if d.get('r',0)>0 and not d.get('lb','').startswith('watch:'): J.append((d['t']-d['r'],d['t'],(d.get('cu',0)+d.get('cs',0))/d['r'],d['c'],d.get('cps') or 0))
    tmin=min(j[0] for j in J)
    def leased(t):
        u=r=pk=0;n=0
        for s,e,a,c,p in J:
            if s<=t<e: u+=a;r+=c;pk+=min(p,c) if p else a;n+=1
        return u,r,pk,n
    rows=[];req={}
    for d in events(h):
        if d['event']=='requested': req[d['id']]=d
        if d['event']=='waiting' and d['time']>=tmin:
            m=re.match(r'([\d.]+) of [\d.]+ cores free',d.get('reason',''))
            if m:
                free=float(m.group(1)); u,r,pk,n=leased(d['time'])
                rows.append((free,d.get('cores',0),u,r,pk,n,d))
    if not rows: continue
    print(f'\n===== {h} C={C}: {len(rows)} "N of C cores free" waiting events in the telemetry window')
    fr=[x[0] for x in rows];need=[x[1] for x in rows]
    print(f' measured free cores when told to wait: median {st.median(fr):.1f} p25 {q(fr,.25):.1f} p75 {q(fr,.75):.1f}; requested cores median {st.median(need):.0f}; short by median {st.median([n-f for f,n,*_ in rows]):.1f} cores')
    busy=[C-x[0] for x in rows]; lu=[x[2] for x in rows]; other=[C-x[0]-x[2] for x in rows]
    print(f' busy (C-free) median {st.median(busy):.1f}; leased avg use at that moment median {st.median(lu):.1f} (leased peak-sum median {st.median([x[4] for x in rows]):.1f}, reserved median {st.median([x[3] for x in rows]):.1f}, {st.median([x[5] for x in rows]):.0f} leases)')
    print(f' => busy not explained by leases\' average use (unleased work + bursts + warm-up claims): median {st.median(other):.1f} cores, p25 {q(other,.25):.1f}, p75 {q(other,.75):.1f}')
    print(f' share of these waits where free >= 1 core: {100*sum(f>=1 for f in fr)/len(fr):.0f}%; free >= 2: {100*sum(f>=2 for f in fr)/len(fr):.0f}%; free>=half the request: {100*sum(f>=n/2 for f,n,*_ in rows)/len(rows):.0f}%')
    el=[x for x in rows if x[6].get('min_cores')]
    print(f' elastic requests among them: {len(el)} ({100*len(el)/len(rows):.0f}%), their min_cores median {st.median([x[6]["min_cores"] for x in el]) if el else 0}')
