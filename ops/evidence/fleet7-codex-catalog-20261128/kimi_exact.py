"""One non-streaming kimi-k3.1-pro exact-reply request through a CLIProxy host. Prints no key.

Usage: python3 kimi_exact.py <base-url> <label>
"""
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

base, label = sys.argv[1].rstrip('/'), sys.argv[2]
key = subprocess.check_output([os.path.expanduser('~/.local/bin/cliproxy-codex-token')], text=True).strip()
want = 'FLEET7_KIMI'
body = {'model': 'kimi-k3.1-pro', 'max_tokens': 1024, 'stream': False,
        'messages': [{'role': 'user', 'content': 'Reply with exactly: ' + want}]}
req = urllib.request.Request(base + '/v1/chat/completions', data=json.dumps(body).encode(),
                             headers={'Authorization': 'Bearer ' + key, 'Content-Type': 'application/json'})
started = time.time()
out = {'check': 'kimi exact reply', 'host': label, 'model': body['model']}
try:
    with urllib.request.urlopen(req, timeout=180) as r:
        d = json.loads(r.read())
        out['status'] = r.status
        msg = d['choices'][0]['message']
        out.update(text_matches=(msg.get('content') or '').strip() == want, finish_reason=d['choices'][0].get('finish_reason'),
                   served_model=d.get('model'), usage=d.get('usage'))
except urllib.error.HTTPError as e:
    out.update(status=e.code, error=e.read().decode('utf-8', 'replace')[:240], text_matches=False)
out['seconds'] = round(time.time() - started, 1)
out['ok'] = out.get('status') == 200 and out['text_matches']
print(json.dumps(out))
sys.exit(0 if out['ok'] else 1)
