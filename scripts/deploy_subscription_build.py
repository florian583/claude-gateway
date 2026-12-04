"""Explicit on-host operator rollout. Never called by tests or observation endpoints."""
import argparse
import hashlib
import http.client
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
from urllib.parse import urlsplit


SIGNING_IDENTITY = 'com.florianvidal.claude-proxy'


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def sign(path):
    subprocess.run(['codesign', '--force', '--sign', '-', '--identifier', SIGNING_IDENTITY, str(path)],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    subprocess.run(['codesign', '--verify', '--strict', str(path)], check=True)


def warm_exec(target):
    # A freshly replaced launchd binary is intermittently killed at first spawn with
    # SIGKILL/CODESIGNING "Launch Constraint Violation" on macOS 26. Executing it here
    # forces kernel validation while the running instance is still untouched, and a
    # failure stays a deploy-time error instead of a service outage.
    for attempt in range(3):
        try:
            out = subprocess.check_output([str(target), 'version'], text=True,
                                          stderr=subprocess.DEVNULL).strip()
            if out.startswith('claude-proxy config-v1 source='):
                return True
        except (subprocess.CalledProcessError, OSError):
            pass
        time.sleep(1 + attempt)
    return False


def main():
    p = argparse.ArgumentParser()
    p.add_argument('--candidate', type=Path, required=True)
    p.add_argument('--binary-sha256', required=True)
    p.add_argument('--source-hash', required=True)
    p.add_argument('--expected-old-source', required=True)
    a = p.parse_args()
    home = Path.home()
    target = home/'.config/claude-proxy/bin/claude-proxy'
    target.parent.mkdir(parents=True, exist_ok=True)
    target = target.resolve(strict=True)
    config = home/'.config/claude-proxy/config.json'
    if digest(a.candidate) != a.binary_sha256:
        raise SystemExit('Candidate checksum mismatch')
    old_version = subprocess.check_output([str(target), 'version'], text=True).strip()
    new_version = subprocess.check_output([str(a.candidate), 'version'], text=True).strip()
    if old_version != 'claude-proxy config-v1 source='+a.expected_old_source:
        raise SystemExit('Deployed source changed; refusing overwrite')
    if new_version != 'claude-proxy config-v1 source='+a.source_hash:
        raise SystemExit('Candidate source mismatch')
    subprocess.run([str(a.candidate), '--config', str(config), 'validate-config'], check=True)
    backup = target.with_name('claude-proxy.before-subscription-cleanup-'+digest(target)[:12])
    if backup.exists() and digest(backup) != digest(target):
        raise SystemExit('Backup collision')
    if not backup.exists():
        shutil.copy2(target, backup)
    fd, temporary = tempfile.mkstemp(dir=target.parent, prefix='.claude-proxy-rollout-')
    os.close(fd)
    try:
        shutil.copyfile(a.candidate, temporary)
        os.chmod(temporary, 0o755)
        sign(temporary)
        os.replace(temporary, target)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)
    if not warm_exec(target):
        sign(target)
        if not warm_exec(target):
            raise SystemExit('New binary killed at exec; running instance left untouched')
    label = 'gui/'+str(os.getuid())+'/com.florianvidal.anthropic-proxy'
    subprocess.run(['launchctl', 'kickstart', '-k', label], check=True)
    c = json.loads(config.read_text())
    url = urlsplit('http://'+c['listen'])
    healthy = False
    # The plist grants the old instance up to 150s to drain in-flight streams
    # before launchd starts the replacement, so the health probe must outwait
    # that window instead of rolling back a deploy that is merely draining.
    for _ in range(340):
        conn = http.client.HTTPConnection(url.hostname, url.port, timeout=2)
        try:
            conn.request('GET', '/status')
            response = conn.getresponse()
            status = json.loads(response.read(65536))
            healthy = response.status == 200 and status.get('sourceHash') == a.source_hash
        except (OSError, ValueError, http.client.HTTPException):
            pass
        finally:
            conn.close()
        if healthy:
            break
        time.sleep(0.5)
    if not healthy:
        # Preserve known-good binary; no credential or config rollback required.
        fd, rollback = tempfile.mkstemp(dir=target.parent, prefix='.claude-proxy-rollback-')
        os.close(fd)
        shutil.copy2(backup, rollback)
        sign(rollback)
        os.replace(rollback, target)
        warm_exec(target)
        subprocess.run(['launchctl', 'kickstart', '-k', label], check=True)
        raise SystemExit('Health failed; previous binary restored')
    print(json.dumps({'healthy': healthy, 'pid': status['pid'], 'sourceHash': a.source_hash,
                      'binarySHA256': digest(target), 'backup': backup.name,
                      'providers': sorted(c['providers']),
                      'clineModels': [k for k, m in c['models'].items() if m['provider'] == 'clinepass'],
                      'flashPool': c['modelPools']['glm-5.3-flash']['models']}))


if __name__ == '__main__':
    main()
