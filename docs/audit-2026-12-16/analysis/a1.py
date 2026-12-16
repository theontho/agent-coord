import sys;sys.path.insert(0,'.')
from load import *
import statistics as st,time,re
G=2**30
def q(v,p):
    v=sorted(v); return v[min(len(v)-1,int(p*len(v)))] if v else float('nan')
def reason_cat(r):
    r=(r or '').lower()
    if 'cores free' in r or 'core' in r and 'free' in r: return 'cores'
    for k in ['memory','mem','lock','exclusive','headroom','disk','fair','reserv','line','behind','pressure','paused','quota','slot']:
        if k in r: return {'mem':'memory','line':'behind line','behind':'behind line','paused':'pressure'}.get(k,k)
    return 'other:'+r[:30]
for h,(C,M) in HOSTS.items():
    E=[d for d in events(h)]
    ended=[d for d in E if d['event']=='ended' and not d.get('held') and d.get('label','')[:6]!='watch:']
    held=[d for d in E if d['event']=='ended' and d.get('held')]
    print(f'\n===== {h} ({C} cores, {M}G): {len(ended)} run jobs, {len(held)} holds')
    # weekly trend
    wk=collections.defaultdict(list)
    for d in ended: wk[int((d['time']-1794009600)//(7*86400))].append(d)
    print('week  jobs agents labels  run_h wait_h  wait/run  %waited  p50w  p90w  p50run  %<30s  %<60s  req_coreh  memratio_med  coreratio_med  fail%  elastic%')
    for w in sorted(wk):
        J=wk[w];r=[d.get('run',0) for d in J];wt=[d.get('wait',0) for d in J]
        mr=[d['mem_peak']/d['mem'] for d in J if d.get('mem_peak') and d.get('mem')]
        cr=[d['cores_peak']/d['cores'] for d in J if d.get('cores_peak') is not None and d.get('cores') and d.get('run',0)>=30]
        ww=[x for x in wt if x>5]
        print(f"{time.strftime('%m-%d',time.gmtime(1794009600+w*7*86400))} {len(J):5d} {len(set(d['agent'] for d in J)):5d} {len(set(d['label'] for d in J)):5d} {sum(r)/3600:7.0f} {sum(wt)/3600:6.0f} {sum(wt)/max(1,sum(r)):8.2f} {100*len(ww)/len(J):7.0f} {q(ww,.5):6.0f} {q(ww,.9):5.0f} {st.median(r):6.0f} {100*sum(x<30 for x in r)/len(J):6.0f} {100*sum(x<60 for x in r)/len(J):6.0f} {sum(d['cores']*d.get('run',0) for d in J)/3600:9.0f} {st.median(mr) if mr else 0:12.2f} {st.median(cr) if cr else 0:13.2f} {100*sum(1 for d in J if d.get('code') not in (0,None))/len(J):6.0f} {100*sum(1 for d in J if d.get('max_cores'))/len(J):6.0f}")
    r=[d.get('run',0) for d in ended];wt=[d.get('wait',0) for d in ended]
    print('totals: run h %.0f wait h %.0f; jobs waited>5s %d (%.0f%%); wait>run %d; wait h by jobs running <60s: %.0f, <5min: %.0f'%(sum(r)/3600,sum(wt)/3600,sum(x>5 for x in wt),100*sum(x>5 for x in wt)/len(ended),sum(a>b for a,b in zip(wt,r)),sum(d.get('wait',0) for d in ended if d.get('run',0)<60)/3600,sum(d.get('wait',0) for d in ended if d.get('run',0)<300)/3600))
    print('run-time share: jobs<60s hold %.1f%% of run hours; jobs>10min: %d jobs hold %.0f%% of run hours'%(100*sum(x for x in r if x<60)/sum(r),sum(x>600 for x in r),100*sum(x for x in r if x>600)/sum(r)))
    # waiting reasons weighted by events
    rc=collections.Counter()
    for d in E:
        if d['event']=='waiting': rc[reason_cat(d.get('reason'))]+=1
    print('waiting-event reasons:',rc.most_common(12))
    cc=collections.Counter((d['cores'],round(d['mem']/G)) for d in ended)
    print('top request sizes:',[(k,f'{100*v/len(ended):.0f}%') for k,v in cc.most_common(6)])
    print('why:',collections.Counter(d.get('why') for d in ended if d.get('why')).most_common(8))
    can=[d for d in E if d['event']=='cancelled']
    print('cancelled',len(can),'median waited',st.median([d.get('waited',d.get('wait',0)) or 0 for d in can]) if can else 0, collections.Counter((d.get('why') or d.get('reason') or '')[:30] for d in can).most_common(4))
