import json,glob,os,collections
import os
D=os.environ.get('AC_AUDIT_DATA','data')  # one folder per host: mac, big, small
def events(host):
    fs=sorted(glob.glob(f'{D}/{host}/history.jsonl*'),key=lambda f:(-int(f.rsplit('.',1)[1]) if f[-1].isdigit() else 1))
    for f in fs:
        for l in open(f,errors='replace'):
            try: yield json.loads(l)
            except Exception: pass
HOSTS={'mac':(10,28.0),'big':(12,58.7),'small':(8,26.7)}
