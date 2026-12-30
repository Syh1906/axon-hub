#!/usr/bin/env python3
"""Run from a Linux Compose directory with a verified deployment.json.

Only `images --apply` deletes images. The other jobs write local monitoring state.
"""

import argparse
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile

import maintenance

REPO = 'ghcr.io/syh1906/axon-hub'
DIGEST = re.compile(r'sha256:[0-9a-f]{64}')
RELEASE = re.compile(r'v\d+\.\d+\.\d+(?:-(?:beta|rc)\d+)?-fork\.\d+')
DEPLOY = Path('deployment.json')


def now():
    return dt.datetime.now(dt.timezone.utc).isoformat()


def save(path, value):
    fd, name = tempfile.mkstemp(dir=path.parent)
    staged = Path(name)
    try:
        with os.fdopen(fd, 'w', encoding='utf-8') as f:
            json.dump(value, f, ensure_ascii=False, indent=2)
            f.write('\n')
            f.flush()
            os.fsync(f.fileno())
        os.replace(staged, path)
    finally:
        staged.unlink(missing_ok=True)


def check_capacity(config, state):
    disks = maintenance.capacity(config)
    if not disks:
        raise ValueError('no monitored filesystems')
    level = max((disk['level'] for disk in disks), key=('ok', 'warning', 'critical').index)
    priority = {'ok': 6, 'warning': 4, 'critical': 2}[level]
    report = dict(sampled_at=now(), level=level, filesystems=disks)
    print(f'<{priority}>' + json.dumps(report), flush=True)
    save(state / 'capacity.json', report)
    return 0 if level == 'ok' else 2


def snapshot(config, state):
    report = maintenance.status(config)
    report['wal_bytes'] = int(maintenance.sql(config, 'SELECT coalesce(sum(size),0) FROM pg_ls_waldir()'))
    path = state / 'daily.json'
    days = json.loads(path.read_bytes()) if path.exists() else {}
    days[report['sampled_at'][:10]] = report
    save(path, {k: days[k] for k in sorted(days)[-90:]})
    print('database_bytes', report['database_bytes'], 'wal_bytes', report['wal_bytes'])
    return 2 if report['wal_archiving']['error_pending'] else 0


def docker(*args):
    return maintenance.run(['docker', *args], timeout=30).decode().strip()


def checked_receipt(deployment):
    name = deployment['receiptFile']
    if not re.fullmatch(r'upgrade-[A-Za-z0-9_.-]+\.json', name) or Path(name).is_symlink():
        raise ValueError('unexpected deployment receipt path')
    receipt = json.loads(Path(name).read_bytes())
    manifest = Path('release.json').read_bytes()
    if (deployment['status'] != 'verified' or receipt['phase'] != 'verified'
            or receipt['configurationBackup'] != 'removed' or not receipt['previousImageRetained']
            or receipt['manifestSHA256'] != hashlib.sha256(manifest).hexdigest()):
        raise ValueError('incomplete rollout or mismatched manifest')
    for key in ('image', 'previousImage', 'version', 'previousVersion', 'commit', 'verifiedAt'):
        if not receipt[key] or receipt[key] != deployment[key]:
            raise ValueError('deployment and receipt disagree: ' + key)
    release = json.loads(manifest)
    if any(release[k] != receipt[k] for k in ('image', 'version', 'commit')):
        raise ValueError('wrong release')
    for key in ('image', 'previousImage'):
        repo, _, digest = receipt[key].partition('@')
        if repo != REPO or not DIGEST.fullmatch(digest):
            raise ValueError('expected pinned AxonHub images')
    if receipt['image'] == receipt['previousImage'] or not RELEASE.fullmatch(receipt['version']):
        raise ValueError('expected a release and a distinct rollback image')
    return receipt


def check_live(config, receipt):
    fmt = '{{.Id}} {{.Config.Image}} {{.Image}} {{.State.Health.Status}}'
    app, pg = docker('inspect', '--format', fmt, config['app'], config['db']).splitlines()
    image = receipt['image']
    if (app.split() != [receipt['appID'], image, image.split('@')[1], 'healthy']
            or pg.split()[-1] != 'healthy'
            or image not in docker('compose', 'config', '--images', 'axonhub').splitlines()):
        raise RuntimeError('running containers or compose no longer match deployment')
    for side in ('local', 'public'):
        live = json.loads(maintenance.run(['curl', '-fsS', '--max-time', '10', config[side] + '/health']))
        if (receipt[side]['health'] != 'healthy' or live['status'] != 'healthy'
                or live['version'] != receipt['version'] or live['build']['commit'] != receipt['commit']):
            raise RuntimeError(side + ' health or release identity mismatch')


def inventory():
    ids = sorted(set(docker('image', 'ls', '--no-trunc', '--format', '{{.ID}}', REPO).splitlines()))
    if not ids or not all(DIGEST.fullmatch(i) for i in ids):
        raise ValueError('unexpected image inventory')
    fmt = ('[{{json .Id}},{{json .RepoDigests}},{{json .RepoTags}},{{json .Created}},'
           '{{json (index .Config.Labels "org.opencontainers.image.version")}},'
           '{{json (index .Config.Labels "org.opencontainers.image.revision")}}]')
    return {row[0]: row[1:] for row in map(json.loads, docker('image', 'inspect', '--format', fmt, *ids).splitlines())}


def in_use():
    containers = docker('ps', '-aq', '--no-trunc').splitlines()
    if not containers:
        raise RuntimeError('no containers found')
    return set(docker('inspect', '--type', 'container', '--format', '{{.Image}}', *containers).splitlines())


def removal_plan(receipt, images, used):
    current, previous = (receipt[k].split('@')[1] for k in ('image', 'previousImage'))
    for digest, key, version, commit in ((current, 'image', 'version', 'commit'),
                                         (previous, 'previousImage', 'previousVersion', 'previousCommit')):
        refs, _, _, label, revision = images[digest]
        if receipt[key] not in refs or label != receipt[version] or revision != receipt[commit]:
            raise ValueError('missing or mismatched protected release: ' + key)
    cutoff = dt.datetime.fromisoformat(images[current][2].replace('Z', '+00:00'))
    plan = []
    for digest, (refs, tags, created, version, _) in images.items():
        ref = REPO + '@' + digest
        if digest in (current, previous) or digest in used:
            continue
        # A pre-pulled build can be present while the old deployment is still verified.
        # Containerd also reports digest-only references in RepoTags on some hosts.
        if (refs == [ref] and (not tags or tags == [ref]) and RELEASE.fullmatch(version or '')
                and dt.datetime.fromisoformat(created.replace('Z', '+00:00')) < cutoff):
            plan.append(ref)
    return sorted(plan)


def clean_images(config, state, apply):
    deployment = json.loads(DEPLOY.read_bytes())
    receipt = checked_receipt(deployment)
    check_live(config, receipt)
    images = inventory()
    plan = removal_plan(receipt, images, in_use())
    if not apply:
        print(json.dumps({'would_remove': plan}))
        return 0
    before = shutil.disk_usage('.').free
    report = dict(started_at=now(), receipt=deployment['receiptFile'], current=receipt['image'],
                  rollback=receipt['previousImage'], free_before=before, removed=[], completed=False)
    # Keep the original verified receipt immutable, including its deployment timestamps.
    log = state / 'images.json'
    save(log, report)
    for ref in plan:
        current = inventory()
        if (json.loads(DEPLOY.read_bytes()) != deployment or current != images
                or ref not in removal_plan(receipt, current, in_use())):
            raise RuntimeError('deployment, references or inventory changed during cleanup')
        docker('image', 'rm', '--no-prune', ref)
        del images[ref.split('@')[1]]
        report['removed'].append(ref)
        save(log, report)
    if inventory() != images:
        raise RuntimeError('image inventory did not converge')
    check_live(config, receipt)
    after = shutil.disk_usage('.').free
    report.update(completed=True, finished_at=now(), free_after=after, free_delta=after - before)
    save(log, report)
    supplement = state / (deployment['receiptFile'] + '.images.json')
    if plan or not supplement.exists():
        save(supplement, report)
    print(json.dumps(report))
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('operation', choices=('images', 'capacity', 'snapshot'))
    parser.add_argument('--config', required=True)
    parser.add_argument('--apply', action='store_true', help='remove eligible local images')
    args = parser.parse_args()
    config = maintenance.load_config(args.config)
    state = Path(config['state_directory'])
    if args.operation == 'capacity':
        return check_capacity(config, state)
    if args.operation == 'snapshot':
        return snapshot(config, state)
    # The deployer locks the directory inode before switching Compose and writes
    # deployment.json just before it finishes the receipt. Wait on that same lock.
    import fcntl
    lock = os.open('.', os.O_RDONLY | os.O_DIRECTORY)
    try:
        fcntl.flock(lock, fcntl.LOCK_EX)
        return clean_images(config, state, args.apply)
    finally:
        os.close(lock)


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, KeyError, OSError, RuntimeError) as error:
        sys.exit(f'Compose maintenance failed: {error}')
