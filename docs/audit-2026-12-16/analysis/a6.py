import sys;sys.path.insert(0,'.')
from load import *
import statistics as st,math
def q(v,p):
    v=sorted(v); return v[min(len(v)-1,int(p*len(v)))] if v else float('nan')
for h in HOSTS:
    E=[d for d in events(h) if d['event']=='ended' and not d.get('held') and not d.get('label','').startswith('watch:') and d.get('run',0)>0]
    tcut=max(d['time'] for d in E)-21*86400
    E=[d for d in E if d['time']>tcut]
    print(f'\n===== {h}: last 21 days, {len(E)} jobs')
    print(' run-length bucket   jobs  share  run_h  wait_h  %waited  mean_wait  stretch_p50  stretch_p90  stretch_mean')
    for lo,hi,n in [(0,30,'<30s'),(30,120,'30s-2m'),(120,600,'2-10m'),(600,3600,'10-60m'),(3600,1e9,'>1h')]:
        B=[d for d in E if lo<=d['run']<hi]
        if not B: continue
        s=[(d.get('wait',0)+d['run'])/d['run'] for d in B]
        print(f' {n:16s} {len(B):6d} {100*len(B)/len(E):5.0f}% {sum(d["run"] for d in B)/3600:6.0f} {sum(d.get("wait",0) for d in B)/3600:7.0f} {100*sum(d.get("wait",0)>5 for d in B)/len(B):7.0f}% {sum(d.get("wait",0) for d in B)/len(B):9.0f}s {q(s,.5):11.1f} {q(s,.9):12.1f} {sum(s)/len(s):12.1f}')
    H=[d for d in E if d.get('expect_source')=='history' and d.get('expect',0)>0]
    if H:
        r=[d['run']/d['expect'] for d in H]
        ok=sum(0.5<=x<=2 for x in r)
        print(f' run-time prediction (expect from history, n={len(H)}, {100*len(H)/len(E):.0f}% of jobs): within 2x for {100*ok/len(H):.0f}%; actual/expected median {st.median(r):.2f} p10 {q(r,.1):.2f} p90 {q(r,.9):.2f}')
        # classification power: predicted short (<120s) vs actual
        ps=[d for d in H if d['expect']<120]; 
        print(f' predicted <2 min: {len(ps)} jobs, of which actually <2 min: {100*sum(d["run"]<120 for d in ps)/max(1,len(ps)):.0f}%, actually >10 min: {100*sum(d["run"]>600 for d in ps)/max(1,len(ps)):.1f}%; they carried {sum(d.get("wait",0) for d in ps)/3600:.0f} wait-h')
    print(' expect_source:',collections.Counter(d.get('expect_source') for d in E).most_common())
