import hashlib
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import compose_disk as disk


def image(n):
    return 'sha256:' + f'{n:064x}'


def ref(n):
    return disk.REPO + '@' + image(n)


def release(n):
    return [[ref(n)], [ref(n)], f'2026-11-{n:02}T08:01:02Z', f'v1.0.0-rc1-fork.{n}', f'{n:040x}']


class ComposeDiskTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(temp.name)
        self.state = Path(temp.name)
        self.images = {image(n): release(n) for n in range(1, 10)}
        self.deployment = dict(status='verified', receiptFile='upgrade-test.json', image=ref(8), previousImage=ref(7),
                               commit=release(8)[4], version=release(8)[3], previousVersion=release(7)[3], verifiedAt='2026-11-08')
        disk.DEPLOY.write_text(json.dumps(self.deployment))
        manifest = json.dumps(self.deployment).encode()
        Path('release.json').write_bytes(manifest)
        self.receipt = dict(self.deployment, phase='verified', configurationBackup='removed', previousImageRetained=True,
                            previousCommit=release(7)[4], manifestSHA256=hashlib.sha256(manifest).hexdigest())
        self.receipt_path = Path(self.deployment['receiptFile'])
        self.receipt_path.write_text(json.dumps(self.receipt))

    def test_only_unreferenced_older_digest_only_releases_are_candidates(self):
        self.images[image(1)][1] = []
        self.images[image(2)][0].append('other/repo@' + image(2))
        self.images[image(3)][1].append('local:manual')
        self.images[image(4)][3] += '+snapshot.123.1.1'
        self.images[image(5)][3] = ''
        self.assertEqual(disk.removal_plan(self.receipt, self.images, {image(6), image(8)}), [ref(1)])

    def test_reject_missing_or_mislabeled_rollback(self):
        for bad in (None, release(2), [[], [], '', '', '']):
            images = dict(self.images)
            if bad is None:
                del images[image(7)]
            else:
                images[image(7)] = bad
            with self.assertRaises((KeyError, ValueError)):
                disk.removal_plan(self.receipt, images, set())

    def test_unverified_or_stale_receipt_stops_before_docker(self):
        for key, value in [('phase', 'cutover'), ('configurationBackup', 'temporary'), ('image', ref(3)),
                           ('previousImage', ref(6)), ('previousImageRetained', False), ('manifestSHA256', 'incorrect')]:
            with self.subTest(key=key), patch.object(disk, 'docker') as docker:
                self.receipt_path.write_text(json.dumps({**self.receipt, key: value}))
                with self.assertRaises(ValueError):
                    disk.clean_images({}, self.state, True)
                docker.assert_not_called()

    def test_new_container_during_cleanup_preserves_partial_receipt(self):
        with (patch.object(disk, 'check_live'), patch.object(disk, 'inventory', side_effect=lambda: dict(self.images)),
              patch.object(disk, 'in_use', side_effect=[set(), set(), {image(2)}]),
              patch.object(disk, 'docker', side_effect=lambda *args: self.images.pop(args[-1].split('@')[1]))):
            with self.assertRaisesRegex(RuntimeError, 'changed'):
                disk.clean_images({}, self.state, True)
        report = json.loads((self.state / 'images.json').read_bytes())
        self.assertFalse(report['completed'])
        self.assertEqual(report['removed'], [ref(1)])
        self.assertEqual(set(self.images), {image(n) for n in range(2, 10)})

    def test_preview_apply_then_daily_check_preserves_release_receipt(self):
        def remove(*args):
            self.assertEqual(args[:3], ('image', 'rm', '--no-prune'))
            self.images.pop(args[3].split('@')[1])

        with (patch.object(disk, 'check_live'), patch.object(disk, 'in_use', return_value={image(6)}),
              patch.object(disk, 'inventory', side_effect=lambda: dict(self.images)),
              patch.object(disk, 'docker', side_effect=remove)):
            disk.clean_images({}, self.state, False)
            self.assertIn(image(1), self.images)
            disk.clean_images({}, self.state, True)
            disk.clean_images({}, self.state, True)
        self.assertEqual(set(self.images), {image(n) for n in (6, 7, 8, 9)})
        self.assertEqual(json.loads(self.receipt_path.read_bytes()), self.receipt)
        report = json.loads((self.state / 'upgrade-test.json.images.json').read_bytes())
        self.assertTrue(report['completed'])
        self.assertEqual(report['removed'], [ref(n) for n in range(1, 6)])

    def test_thresholds_signal_systemd_and_recover(self):
        gib = disk.maintenance.GIB
        for used, level in ((70, 'warning'), (85, 'critical'), (69, 'ok')):
            usage = disk.shutil._ntuple_diskusage(100*gib, used*gib, (100-used)*gib)
            with patch.object(disk.shutil, 'disk_usage', return_value=usage):
                result = disk.check_capacity({'monitor_paths': ['.']}, self.state)
            self.assertEqual(result, 0 if level == 'ok' else 2)
            self.assertEqual(json.loads((self.state / 'capacity.json').read_bytes())['level'], level)

    def test_daily_replaces_same_day_and_bounds_history(self):
        path = self.state / 'daily.json'
        days = [(disk.dt.date(2026, 1, 1) + disk.dt.timedelta(days=i)).isoformat() for i in range(91)]
        path.write_text(json.dumps(dict.fromkeys(days, {})))
        report = dict(sampled_at=days[-1] + 'T02:00:00Z', database_bytes=123, wal_archiving={'error_pending': False})
        with patch.object(disk.maintenance, 'status', return_value=report), patch.object(disk.maintenance, 'sql', return_value='42'):
            disk.snapshot({}, self.state)
        saved = json.loads(path.read_bytes())
        self.assertEqual(list(saved), days[1:])
        self.assertEqual(saved[days[-1]]['wal_bytes'], 42)
