"""Resets a virtual PC with only its firmware, and counts how often it hangs."""
import json, os, shutil, socket, subprocess, sys, time
cpus, minutes = sys.argv[1], float(sys.argv[2])
d = '/tmp/vm'; os.makedirs(d)
F = '/usr/share/OVMF/'
shutil.copy(F + 'OVMF_VARS_4M.fd', d + '/vars.fd')
def start():
    p = subprocess.Popen(['qemu-system-x86_64', '-machine', 'q35' + os.environ.get('MACHINE', ''), '-accel', os.environ.get('ACCEL', 'kvm'), '-cpu', ('host' if 'ACCEL' not in os.environ else 'max') + os.environ.get('CPU', ''), '-smp', cpus, '-m', '2048', '-display', 'none',
        '-serial', f'file:{d}/con', '-qmp', f'unix:{d}/q,server=on,wait=off', '-drive', f'if=pflash,unit=0,format=raw,readonly=on,file={F}OVMF_CODE_4M.fd',
        '-drive', f'if=pflash,unit=1,format=raw,file={d}/vars.fd', '-nic', 'none', *os.environ.get('EXTRA', '').split(), '-device', 'virtio-rng-pci'])
    time.sleep(1); s = socket.socket(socket.AF_UNIX); s.connect(d + '/q'); f = s.makefile('rw'); f.readline(); return p, f
def q(f, name):
    f.write(json.dumps({'execute': name}) + '\n'); f.flush()
    while 'return' not in json.loads(f.readline()): pass
def booted(since):
    t = time.time()
    while time.time() - t < 30:
        if b'[2J' in open(d + '/con', 'rb').read()[since:]:
            time.sleep(3)
            return True
        time.sleep(0.1)
    return False
n = hangs = 0; end = time.time() + minutes * 60
p, f = start(); q(f, 'qmp_capabilities')
if not booted(0): sys.exit('no first boot: ' + open(d + '/con', errors='replace').read()[-500:])
while time.time() < end:
    size = os.path.getsize(d + '/con'); q(f, 'system_reset'); n += 1
    if not booted(size):
        if not hangs:
            f.write(json.dumps({'execute': 'human-monitor-command', 'arguments': {'command-line': 'info registers'}}) + '\n'); f.flush(); print(f.readline()[:900])
        hangs += 1; print('hang at reset', n, flush=True)
        p.kill(); p.wait(); p, f = start(); q(f, 'qmp_capabilities'); booted(0)
print(f'RESULT {sys.argv[3:]} cpus={cpus} resets={n} hangs={hangs}'); p.kill()
