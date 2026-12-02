"""Stage and qualify one fleet.8 image on its own host.

amd64: qualify on Will in the build's artifacts directory.
arm64: copy the arm64 binary from Will to a fresh Mac staging directory, check its hash,
assemble the arm64 image FROM the live fleet.7 arm64 image, and qualify it on the Mac.

Adapted from codex-catalog-fleet7/stage_images.py; the arm64 parent is pinned explicitly.

Usage: python3 stage_images.py <arch> <source-sha>
"""
import hashlib
import json
import os
import pathlib
import shlex
import shutil
import subprocess
import sys
import tempfile

PARENT_ARM64 = 'sha256:c08a3aac87d305de21eb95d29ad43cdc5e1878a1c99a7f25711d3b38d4216c43'  # fleet.7 arm64 (live)
VERSION = 'v8.0.66-fleet.8'

arch, commit = sys.argv[1:]
assert arch in ['amd64', 'arm64'] and len(commit) == 40
folder = pathlib.Path(__file__).resolve().parent
run = folder / commit[:12]
inputs = json.loads((run / 'will-build-input.json').read_text())
assert inputs['commit'] == commit
host = 'will.local'
art = inputs['build_root'] + '/artifacts'
ssh = ['ssh', '-n', '-o', 'BatchMode=yes', host]
if arch == 'amd64':
    script = '''
set -eu
umask 077
mkdir -p plugins/linux/amd64
cp -p /home/andrew/cliproxy/plugins/linux/amd64/auth-cursor-v2.1.1.so plugins/linux/amd64/
ln -s ../source source
cp build.json amd64-build.json
python3 -B qualify_staging.py --arch amd64
'''
    result = subprocess.run([*ssh, 'cd ' + shlex.quote(art) + ' && sh -c ' + shlex.quote(script)])
    for name in ('amd64-qualification.json', 'amd64-startup.log'):
        subprocess.run(['scp', '-q', '-B', host + ':' + art + '/' + name, str(run)], check=True)
    raise SystemExit(result.returncode)

assert shutil.disk_usage('/System/Volumes/Data').free >= 30 * 1024**3, 'Mac has under 30 GiB free'
mac = pathlib.Path(tempfile.mkdtemp(prefix='cliproxy-fleet8-stage-', dir='/Users/rever/cliproxy-worktrees'))
(run / 'mac-staging-path.txt').write_text(str(mac) + '\n')
context = mac / 'runtime-arm64'
context.mkdir()
for name in ('CLIProxyAPI', 'config.example.yaml'):
    subprocess.run(['scp', '-q', '-B', host + ':' + art + '/runtime-arm64/' + name, str(context / name)], check=True)
subprocess.run(['scp', '-q', '-B', host + ':' + art + '/build.json', str(mac / 'arm64-build.json')], check=True)
report_path = mac / 'arm64-build.json'
report = json.loads(report_path.read_text())
assert report['source_commit'] == commit and report['version'] == VERSION
with (context / 'CLIProxyAPI').open('rb') as stream:
    assert hashlib.file_digest(stream, 'sha256').hexdigest() == report['binaries']['arm64']
(context / 'CLIProxyAPI').chmod(0o755)
(mac / 'source/ops').mkdir(parents=True)
manifest_bytes = subprocess.check_output(['git', '-C', '/Users/rever/cliproxy', 'show', f'{commit}:ops/fleet-release.json'])
(mac / 'source/ops/fleet-release.json').write_bytes(manifest_bytes)
pin = json.loads(manifest_bytes)['cursor_plugin']['libraries']['arm64']
(mac / 'plugins/linux/arm64').mkdir(parents=True)
shutil.copy2(pathlib.Path('/Users/rever/cliproxy/plugins/linux/arm64') / pin['filename'], mac / 'plugins/linux/arm64')
shutil.copy2(folder / 'qualify_staging.py', mac / 'qualify_staging.py')
tag = 'cliproxy-fleet:' + VERSION
tags = [tag, tag + '-arm64']
for name in tags:
    assert subprocess.run(['docker', 'image', 'inspect', name], capture_output=True).returncode != 0, name
parent = json.loads(subprocess.check_output(['docker', 'image', 'inspect', PARENT_ARM64]))[0]
assert parent['Architecture'] == 'arm64'
(context / 'Dockerfile').write_text(f'FROM {PARENT_ARM64}\nCOPY CLIProxyAPI /CLIProxyAPI/CLIProxyAPI\n'
                                    'COPY config.example.yaml /CLIProxyAPI/config.example.yaml\n')
with (run / 'arm64-image-build.log').open('x') as log:
    subprocess.run(['docker', 'build', '--pull=false', '--network=none', '--platform', 'linux/arm64',
                    '--label', 'org.opencontainers.image.revision=' + commit,
                    '--label', 'org.opencontainers.image.version=' + VERSION,
                    '-t', tags[0], '-t', tags[1], str(context)],
                   stdout=log, stderr=subprocess.STDOUT, env=dict(os.environ, DOCKER_BUILDKIT='0', DO_NOT_TRACK='1'),
                   check=True)
image = json.loads(subprocess.check_output(['docker', 'image', 'inspect', tag]))[0]
assert image['Architecture'] == 'arm64' and image['Config']['Labels']['org.opencontainers.image.revision'] == commit
report['parent_arm64'] = PARENT_ARM64
report['arm64_image'] = {'id': image['Id'], 'architecture': image['Architecture'], 'labels': image['Config']['Labels']}
report_path.write_text(json.dumps(report, indent=2) + '\n')
result = subprocess.run(['python3', '-B', str(mac / 'qualify_staging.py'), '--arch', 'arm64'])
for name in ('arm64-qualification.json', 'arm64-build.json', 'arm64-startup.log'):
    if (mac / name).exists():
        (run / name).write_bytes((mac / name).read_bytes())
raise SystemExit(result.returncode)
