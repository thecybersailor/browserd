#!/usr/bin/env python3
"""Check real Chromium cleanup in an isolated, disposable local image.

Usage: python3 scripts/verify-session-cleanup.py --image browserd:local --output /tmp/browserd-cleanup
No production endpoints, credentials, volumes or network are used.
"""
import argparse
import json
from pathlib import Path
import subprocess
import uuid

CHECK = r'''
import collections, glob, json, os, time, urllib.request, urllib.error

def request(method, path, body=None):
    req = urllib.request.Request('http://127.0.0.1:7011' + path,
        data=None if body is None else json.dumps(body).encode(), method=method,
        headers={'Content-Type': 'application/json'})
    try:
        with urllib.request.urlopen(req, timeout=30) as response:
            return response.status, json.load(response)
    except urllib.error.HTTPError as error:
        return error.code, json.load(error)

assert open('/proc/1/comm').read().strip() == 'tini', 'image does not run tini as PID 1'
for attempt in range(60):
    try:
        if request('GET', '/healthz')[0] == 200: break
    except urllib.error.URLError: pass
    time.sleep(0.5)
else: raise AssertionError('browserd did not become healthy')

fingerprint = {
    'seed': 'cleanup-test', 'locale': 'en-US', 'languages': ['en-US'],
    'acceptLanguage': 'en-US', 'timezone': 'UTC', 'platform': 'Linux x86_64',
    'os': 'Linux', 'userAgent': 'Mozilla/5.0 Chrome/125.0.0.0 Safari/537.36',
    'viewportWidth': 800, 'viewportHeight': 600, 'screenWidth': 800,
    'screenHeight': 600, 'deviceScaleFactor': 1, 'hardwareConcurrency': 2,
    'deviceMemory': 4, 'webglVendor': 'test', 'webglRenderer': 'test',
}

def create(ttl):
    status, out = request('POST', '/v1/sessions', {
        'profilePath': '/cleanup-test/profile.tgz', 'ttlSec': ttl,
        'fingerprint': fingerprint,
    })
    assert status == 200, (status, out)
    sid = out['data']['runtimeSessionId']
    status, out = request('POST', '/v1/sessions/' + sid + '/navigate', {
        'url': 'about:blank', 'request_id': sid + '-navigate', 'executionTimeoutMs': 10000,
    })
    assert status == 202, (status, out)
    task_id = out['data']['browserd_task_id']
    for attempt in range(15):
        status, task = request('POST', '/v1/tasks/' + task_id + '/watch', {'timeoutMs': 1000})
        assert status == 200, (status, task)
        if task['data']['state'] != 'running': break
    assert task['data']['state'] == 'succeeded', task
    return sid

def extra_processes():
    found = []
    for path in glob.glob('/proc/[0-9]*/stat'):
        try:
            pid = int(path.split('/')[2]); text = open(path).read()
            name = text[text.index('(')+1:text.rindex(')')]
            state = text[text.rindex(')')+2:].split()[0]
        except (FileNotFoundError, ProcessLookupError): continue
        if pid in (1, os.getpid()) or name == 'browserd': continue
        found.append({'pid': pid, 'name': name, 'state': state})
    return found

def assert_reaped():
    # Reparenting and init's waitpid are asynchronous, so allow a bounded drain.
    for attempt in range(50):
        remaining = extra_processes()
        if not remaining: return
        time.sleep(0.1)
    raise AssertionError(('processes remain after cleanup', remaining))

checks = []
for index in range(3):
    sid = create(60)
    started = time.monotonic()
    status, result = request('DELETE', '/v1/sessions/' + sid)
    assert status == 200 and result['data']['deleted'], (status, result)
    assert not os.path.exists('/tmp/browserd/sessions/' + sid)
    assert_reaped()
    checks.append({'case': 'explicit_delete', 'iteration': index+1,
                   'session_id': sid, 'elapsed_sec': round(time.monotonic()-started, 3),
                   'remaining_processes': 0, 'zombies': 0})

sid = create(5)
started = time.monotonic()
while os.path.exists('/tmp/browserd/sessions/' + sid):
    assert time.monotonic()-started < 80, 'TTL session exceeded TTL + scan + cleanup budget'
    time.sleep(0.5)
assert_reaped()
checks.append({'case': 'ttl_expiry', 'session_id': sid,
               'elapsed_sec': round(time.monotonic()-started, 3),
               'remaining_processes': 0, 'zombies': 0})
# Checkpoint shares the same process Wait with Close and must remain compatible.
sid = create(60)
started = time.monotonic()
status, result = request('POST', '/v1/sessions/' + sid + '/profile-candidate', {'candidatePrefix': '/cleanup-test/versions/' + sid})
assert status == 200, (status, result)
assert not os.path.exists('/tmp/browserd/sessions/' + sid)
assert_reaped()
checks.append({'case': 'commit_checkpoint', 'session_id': sid,
               'elapsed_sec': round(time.monotonic()-started, 3),
               'remaining_processes': 0, 'zombies': 0})

# An execution timeout also closes the session, without a concurrent/double Wait.
sid = create(60)
status, result = request('POST', '/v1/sessions/' + sid + '/evaluate', {
    'script': 'await new Promise(() => {});', 'request_id': sid + '-timeout',
    'executionTimeoutMs': 200,
})
assert status == 202, (status, result)
task_id = result['data']['browserd_task_id']
for attempt in range(20):
    status, task = request('POST', '/v1/tasks/' + task_id + '/watch', {'timeoutMs': 1000})
    assert status == 200, (status, task)
    if task['data']['state'] not in ('running', 'cancelling'): break
assert task['data']['state'] == 'timed_out', task
assert not os.path.exists('/tmp/browserd/sessions/' + sid)
assert_reaped()
checks.append({'case': 'task_timeout', 'session_id': sid,
               'remaining_processes': 0, 'zombies': 0})
print(json.dumps({'pid1': 'tini', 'checks': checks}))
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--image', required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    name = 'browserd-cleanup-check-' + uuid.uuid4().hex[:10]
    subprocess.run(['docker', 'run', '-d', '--name', name, '--platform', 'linux/amd64',
                    '--network', 'none', '--memory', '2g', '--cpus', '2',
                    '-e', 'BROWSERD_PROFILE_STORE=memory', '-e', 'BROWSERD_LIVE_ENABLED=true',
                    '-e', 'BROWSERD_PROXY_HOP=off', args.image], check=True, capture_output=True)
    try:
        check = subprocess.run(['docker', 'exec', '-i', name, 'python3', '-'],
                               input=CHECK, text=True, capture_output=True, timeout=210)
        logs = subprocess.run(['docker', 'logs', name], text=True, capture_output=True, check=True)
        log_text = logs.stdout + logs.stderr
        (args.output / 'container.log').write_text(log_text)
        (args.output / 'check.stdout').write_text(check.stdout)
        (args.output / 'check.stderr').write_text(check.stderr)
        check.check_returncode()
        result = json.loads(check.stdout)
        for event in ['created', 'renewed', 'closing', 'expiry_claimed', 'operation_started',
                      'operation_finished', 'close_started', 'close_stage', 'close_completed', 'deleted']:
            assert 'event=' + event in log_text, 'missing lifecycle event: ' + event
        assert 'reason=navigate' in log_text and 'ttl_sec=5' in log_text
        assert 'event=close_failed' not in log_text and 'event=close_wait_timeout' not in log_text
        result['lifecycle_logs_verified'] = True
        result['image'] = args.image
        (args.output / 'result.json').write_text(json.dumps(result, indent=2) + '\n')
        print(json.dumps(result, indent=2))
    finally:
        subprocess.run(['docker', 'rm', '-f', name], check=True, capture_output=True)


if __name__ == '__main__':
    main()
