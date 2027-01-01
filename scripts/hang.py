import json, socket, subprocess, sys, time, base64, glob, re
T = glob.glob('build/qemu/*/qmp.sock')
if not T: sys.exit('no running device')
s = socket.socket(socket.AF_UNIX); s.settimeout(20); s.connect(T[0]); f = s.makefile('rw')
f.readline()
def q(name, **a):
    f.write(json.dumps({'execute': name, 'arguments': a}) + '\n'); f.flush()
    while True:
        r = json.loads(f.readline())
        if 'return' in r or 'error' in r: return r
def shot(tag):
    q('screendump', filename=f'/tmp/{tag}.png', format='png')
    d = base64.b64encode(open(f'/tmp/{tag}.png', 'rb').read()).decode()
    print(f'SHOT-BEGIN {tag}')
    for i in range(0, len(d), 2000): print('SHOT ' + d[i:i+2000])
    print('SHOT-END')
q('qmp_capabilities')
print('status', q('query-status'))
for i in range(2): print('cpus', q('human-monitor-command', **{'command-line': 'info registers -a'})['return'][:1500]); time.sleep(1)
shot('before')
for key in 'w', 'l', 't':
    q('human-monitor-command', **{'command-line': f'sendkey alt-sysrq-{key}'}); time.sleep(3); shot('sysrq-' + key)
q('system_reset')
time.sleep(40)
