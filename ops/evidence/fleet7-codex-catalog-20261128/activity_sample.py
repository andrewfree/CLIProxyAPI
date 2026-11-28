"""Read-only traffic sample for the fleet.7 prepare report (FLEET_DESIGN section 9, activity check).

For each host, sums the proxy container's non-loopback interface rx+tx bytes over two
consecutive 15-second windows. On Will, also counts TCP connections on port 8317 with a
receive or send in the last 30 seconds (ss -tin lastrcv/lastsnd). Prints one JSON line.
"""
import datetime
import json
import re
import subprocess
import time

WINDOW = 15


def counter(host):
    command = ['docker', 'exec', 'cli-proxy-api', 'cat', '/proc/net/dev']
    if host == 'will':
        command = ['ssh', '-n', '-o', 'BatchMode=yes', 'will.local', 'docker exec cli-proxy-api cat /proc/net/dev']
    total = 0
    for line in subprocess.check_output(command, text=True).splitlines()[2:]:
        name, data = line.split(':', 1)
        if name.strip() != 'lo':
            fields = data.split()
            total += int(fields[0]) + int(fields[8])
    return total


def will_recent():
    out = subprocess.check_output(['ssh', '-n', '-o', 'BatchMode=yes', 'will.local', 'ss -tinH state established "( sport = :8317 )"'],
                                  text=True)
    recent = 0
    for block in re.split(r'\n(?=\S)', out.strip()):
        values = [int(v) for v in re.findall(r'last(?:rcv|snd):(\d+)', block)]
        if values and min(values) < 30000:
            recent += 1
    return recent


samples = {h: [counter(h)] for h in ('m5', 'will')}
for _ in range(2):
    time.sleep(WINDOW)
    for h in samples:
        samples[h].append(counter(h))
windows = {h: [b - a for a, b in zip(v, v[1:])] for h, v in samples.items()}
print(json.dumps({'captured_at': datetime.datetime.now(datetime.timezone.utc).isoformat(), 'window_seconds': WINDOW,
                  'interface_bytes_per_window': windows, 'will_recent_connections': will_recent()}))
