import argparse
import collections
import hashlib
import json
import pathlib
import subprocess
import urllib.request

from fleet_routing import routing_policy_matches, routing_policy_values

parser = argparse.ArgumentParser(description="Verify the running CLIProxy fleet instance.")
parser.add_argument("--require-unlimited-request-logs", action="store_true",
                    help="Require the Mac request logger and disable both local deletion limits.")
args = parser.parse_args()

root = pathlib.Path.cwd()
release = json.loads((root / 'ops/fleet-release.json').read_text())
container = json.loads(subprocess.check_output(['docker', 'inspect', 'cli-proxy-api'], text=True))[0]
arch = json.loads(subprocess.check_output(['docker', 'image', 'inspect', container['Image']], text=True))[0]['Architecture']
values = {}
for line in (root / '.env').read_text().splitlines():
    if '=' in line and not line.startswith('#'):
        key, value = line.split('=', 1)
        values[key] = value.strip().strip('"').strip("'")
key = values['MANAGEMENT_PASSWORD']
def get(path):
    req = urllib.request.Request('http://127.0.0.1:8317' + path, headers={'Authorization': 'Bearer ' + key})
    with urllib.request.urlopen(req, timeout=10) as response:
        return json.load(response), dict(response.headers)
plugins, headers = get('/v0/management/plugins')
auths, _ = get('/v0/management/auth-files')
config, _ = get('/v0/management/config')
plugin = next(p for p in plugins['plugins'] if p['id'] == 'auth-cursor')
filename = root / 'plugins/linux' / arch / release['cursor_plugin']['libraries'][arch]['filename']
observed = {
    'image_id': container['Image'],
    'image_ref': container['Config']['Image'],
    'source_commit': container['Config']['Labels'].get('org.opencontainers.image.revision'),
    'version': next((v for k, v in headers.items() if k.lower() == 'x-cpa-version'), None),
    'health': container['State']['Health']['Status'],
    'plugins_enabled': plugins['plugins_enabled'],
    'cursor_registered': plugin['registered'],
    'cursor_enabled': plugin['effective_enabled'],
    'cursor_version': plugin['metadata']['version'],
    'cursor_sha256': hashlib.sha256(filename.read_bytes()).hexdigest(),
    'usage_statistics_enabled': config.get('usage-statistics-enabled'),
    'quota_cooldown_max_seconds': config.get('quota-cooldown-max-seconds'),
    'save_cooldown_status': config.get('save-cooldown-status'),
    'transient_error_cooldown_seconds': config.get('transient-error-cooldown-seconds'),
    'max_retry_interval': config.get('max-retry-interval'),
    'request_retry': config.get('request-retry'),
    'max_retry_credentials': config.get('max-retry-credentials'),
    'routing': routing_policy_values(config),
    'routing_policy_matches': routing_policy_matches(
        config, release.get('routing_policy', {}).get(arch)
    ),
    'do_not_track': 'DO_NOT_TRACK=1' in container['Config']['Env'],
    'account_counts': dict(collections.Counter(a.get('provider', 'unknown') for a in auths['files'])),
}
expected = {
    'image_id': release['images'][arch],
    'image_ref': release['images'][arch],
    'source_commit': release['source_commit'],
    'version': release['version'],
    'health': 'healthy',
    'plugins_enabled': True,
    'cursor_registered': True,
    'cursor_enabled': True,
    'cursor_version': release['cursor_plugin']['version'],
    'cursor_sha256': release['cursor_plugin']['libraries'][arch]['sha256'],
    'usage_statistics_enabled': False,
    'quota_cooldown_max_seconds': release['runtime_policy'].get('quota-cooldown-max-seconds', 'missing from manifest'),
    'save_cooldown_status': release['runtime_policy'].get('save-cooldown-status', 'missing from manifest'),
    'transient_error_cooldown_seconds': release['runtime_policy'].get('transient-error-cooldown-seconds', 'missing from manifest'),
    'max_retry_interval': release['runtime_policy'].get('max-retry-interval', 'missing from manifest'),
    'request_retry': release['runtime_policy'].get('request-retry', 'missing from manifest'),
    'max_retry_credentials': release['runtime_policy'].get('max-retry-credentials', 'missing from manifest'),
    'routing_policy_matches': True,
    'do_not_track': True,
}
if args.require_unlimited_request_logs:
    observed["request_log"] = config.get("request-log")
    observed["logs_max_total_size_mb"] = config.get("logs-max-total-size-mb")
    observed["error_logs_max_files"] = config.get("error-logs-max-files")
    expected.update(request_log=True, logs_max_total_size_mb=0, error_logs_max_files=0)
failures = [name for name, value in expected.items() if observed.get(name) != value]
print(json.dumps({'platform': arch, 'observed': observed, 'failures': failures}, indent=2))
raise SystemExit(bool(failures))
