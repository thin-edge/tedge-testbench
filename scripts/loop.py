"""Installs a bundle and restarts, again and again, until a restart hangs or the time is over."""
import subprocess, sys, time
SSH = ['ssh', '-p', '2201', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=5', '-o', 'ServerAliveInterval=5', '-o', 'ServerAliveCountMax=2',
       '-o', 'StrictHostKeyChecking=no', '-o', 'UserKnownHostsFile=/dev/null', '-o', 'LogLevel=ERROR', 'root@127.0.0.1']
def run(script, limit=240):
    try:
        r = subprocess.run(SSH + ['sh -s'], input=script, capture_output=True, text=True, timeout=limit)
        return r.returncode, r.stdout + r.stderr
    except subprocess.TimeoutExpired as e:
        return 255, f'timeout {e.stdout}'
def say(*a): print(time.strftime('%H:%M:%S'), *a, flush=True)
def boot_id():
    code, out = run('cat /proc/sys/kernel/random/boot_id', 15)
    return out.strip() if code == 0 else None
READY = '''sysctl -qw kernel.sysrq=1
systemctl enable -q --now mosquitto tedge-agent
for _ in $(seq 40); do
  [ -n "$(tedge mqtt sub --no-topic --retained-only --count 1 --duration 2s te/device/main///cmd/restart)" ] && exit 0; sleep 1; done; exit 1'''
def restart(n, spare):
    old = boot_id()
    code, out = run(READY)
    if code: say('agent not ready', out); sys.exit(2)
    run(('touch /tmp/.reboot_spare; ' if spare else '') + f"tedge mqtt pub -r -q 1 te/device/main///cmd/restart/loop-{n} '{{\"status\":\"init\"}}'")
    t = time.time()
    while time.time() - t < 150:
        new = boot_id()
        if new and new != old:
            say(f'restart {n} spare={spare} ok after {time.time()-t:.0f} s', run('rugix-ctrl system info --json | jq -r .boot.activeGroup; cat /proc/cmdline')[1].split())
            return
        time.sleep(2)
    say(f'HANG at restart {n} spare={spare}, ssh works: {boot_id() == old}')
    print(run('uptime; ps axfww | tail -60; systemctl list-jobs; journalctl -b --no-pager | tail -80; tedge mqtt sub --retained-only --duration 2s "te/device/main///cmd/#"', 60)[1])
    sys.exit(1)
end, n = time.time() + float(sys.argv[1]) * 60, 0
while time.time() < end:
    old = boot_id(); run('sysctl -qw kernel.sysrq=1; systemctl reboot', 20); n += 1; t = time.time()
    while True:
        new = boot_id()
        if new and new != old: break
        if time.time() - t > 240: say(f'HANG at restart {n}'); sys.exit(1)
        time.sleep(1)
    if time.time() - t > 40: say(f'slow restart {n}: {time.time()-t:.0f} s')
say(f'PASS {n} restarts')
