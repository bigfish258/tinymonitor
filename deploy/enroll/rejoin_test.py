import base64
import copy
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parent))
import rejoin as r


class RejoinReleaseTest(unittest.TestCase):
    def test_builds_rejoin_commands_from_each_hub_config(self):
        builder = Path(__file__).with_name('build-rejoin-release.py')
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            for name, port in [('east', 8443), ('west', 8448)]:
                with self.subTest(name=name):
                    url = f'https://{name}.example.test:{port}'
                    source = url + '/agent-rejoin/v1'
                    config = root / f'{name}.json'
                    config.write_text(json.dumps({'enrollment': {'public_url': url}}))
                    release = root / name
                    run = subprocess.run([sys.executable, str(builder), '--hub-config', str(config),
                                          '--output', str(release)], capture_output=True, text=True)
                    self.assertEqual(run.returncode, 0, run.stderr)
                    self.assertIn(source + '/rejoin.sh', run.stdout)
                    self.assertIn('bash -s -- --new', run.stdout)
                    self.assertIn(source, (release / 'rejoin.sh').read_text())
            self.assertEqual((root / 'east/rejoin.py').read_bytes(), (root / 'west/rejoin.py').read_bytes())


class RejoinTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = self.root / 'config'; self.cfg.mkdir()
        self.state = self.root / 'state'; self.state.mkdir()
        self.user = SimpleNamespace(pw_uid=os.getuid(), pw_gid=os.getgid())
        self.job = r.Rejoin(self.cfg, self.state, self.user, root_uid=os.getuid())
        self.original = json.dumps({'agent_id': 'old', 'targets': [{'id': 'kept', 'address': '1.1.1.1'}],
                                    'hub': {'url': 'https://old.example', 'key_id': 'old-key',
                                            'secret_file': '/old.key', 'ca_file': '/old.ca'}}).encode()
        self.job.config.write_bytes(self.original); self.job.config.chmod(0o640)
        self.untouched = ['hub.json', 'agent.key', 'hub-ca.pem']
        for name in self.untouched: (self.cfg / name).write_bytes(b'KEEP '+name.encode())
        (self.state / 'state.json').write_bytes(b'OLD INSTALL STATE')
        self.data = dict(agent_id='self-'+'a'*32, key_id='key-self-'+'a'*32,
                         hub_url='https://new.example:9443', ca_pem='test-ca',
                         targets=[{'id': 'NOT-USED', 'address': '8.8.8.8'}], last_seen_at=None)
        self.addCleanup(patch.stopall)
        patch.object(r.common.os, 'fchown').start()
        self.cmd = patch.object(r, 'command', return_value='active').start()
        patch.object(r.time, 'sleep').start()
        self.job.initialize('https://new.example:8443', 'b'*64, True)

    def status(self, timestamp):
        return dict(self.data, last_seen_at=timestamp)

    def execute(self, statuses, claim=None):
        with patch.object(r.common, 'claim_with_recovery', return_value=claim or self.data), \
                patch.object(r.common, 'redeem', side_effect=statuses):
            self.job.execute(attempts=2, delay=0)

    def test_success_preserves_targets_hub_keys_and_installer_state(self):
        self.execute([self.data, self.status('2026-09-09T01:00:01Z')])
        self.assertEqual(self.job.state['phase'], 'complete')
        config = json.loads(self.job.config.read_bytes())
        self.assertEqual(config['targets'], json.loads(self.original)['targets'])
        for name in self.untouched: self.assertEqual((self.cfg / name).read_bytes(), b'KEEP '+name.encode())
        self.assertEqual((self.state/'state.json').read_bytes(), b'OLD INSTALL STATE')
        self.assertEqual(self.job.bytes('before'), self.original)
        self.assertEqual(Path(config['hub']['secret_file']).stat().st_mode & 0o777, 0o600)
        with patch.object(r.common, 'redeem') as redeem, patch.object(r.common, 'claim_with_recovery') as claim:
            self.job.execute(); redeem.assert_not_called(); claim.assert_not_called()

    def test_stale_seen_is_not_success_and_timeout_rolls_back(self):
        stale = self.status('2026-09-09T01:00:00Z')
        with self.assertRaises(r.Error): self.execute([stale, stale, stale])
        self.assertEqual(self.job.config.read_bytes(), self.original)
        self.assertEqual(self.job.state['phase'], 'rolled_back')
        self.assertFalse(self.job.state['confirmed'])
        self.assertEqual(self.job.config.stat().st_mode & 0o777, 0o640)

    def test_restrictive_umask_can_still_stage_readable_credentials(self):
        old = os.umask(0o077)
        try: self.execute([self.data, self.status('2026-09-09T01:00:01Z')])
        finally: os.umask(old)
        folder = self.cfg / ('rejoin-' + self.job.state['tx'])
        self.assertEqual(folder.stat().st_mode & 0o777, 0o750)

    def test_restored_old_config_during_wait_cannot_mark_complete(self):
        def status(*args):
            self.job.write_config(self.original)
            return self.status('2026-09-09T01:00:01Z')
        with patch.object(r.common, 'claim_with_recovery', return_value=self.data), \
                patch.object(r.common, 'redeem', side_effect=[self.data, self.status('2026-09-09T01:00:01Z')]), \
                patch.object(r.time, 'sleep', side_effect=lambda _: self.job.write_config(self.original)), \
                self.assertRaises(r.Error): self.job.execute(delay=0)
        self.assertFalse(self.job.state['confirmed'])

    def test_retry_same_identity_requires_advanced_timestamp(self):
        stale = self.status('2026-09-09T01:00:00Z')
        identity = (self.job.state['secret'], self.job.state['nonce'])
        with self.assertRaises(r.Error): self.execute([stale, stale, stale])
        self.execute([stale, self.status('2026-09-09T01:00:01Z')])
        self.assertEqual((self.job.state['secret'], self.job.state['nonce']), identity)
        self.assertTrue(self.job.state['confirmed'])

    def test_lost_claim_response_keeps_durable_identity_without_restart(self):
        before = self.job.journal.read_bytes()
        def fail(*args):
            self.assertEqual(self.job.journal.read_bytes(), before)
            raise r.Error('network')
        with patch.object(r.common, 'claim_with_recovery', side_effect=fail), self.assertRaises(r.Error):
            self.job.execute()
        self.cmd.assert_not_called()
        self.assertEqual(self.job.config.read_bytes(), self.original)
        self.assertEqual(json.loads(before)['secret'], self.job.state['secret'])
        with self.assertRaises(r.Error): self.job.archive()

    def test_cancel_after_switch_rolls_back(self):
        with patch.object(r.common, 'claim_with_recovery', return_value=self.data), \
                patch.object(r.common, 'redeem', side_effect=[self.data, KeyboardInterrupt()]), \
                self.assertRaises(KeyboardInterrupt):
            self.job.execute(delay=0)
        self.assertEqual(self.job.config.read_bytes(), self.original)
        self.assertEqual(self.job.state['phase'], 'rolled_back')

    def test_restart_failure_restores_config_and_service(self):
        count = 0
        def command(args):
            nonlocal count
            if 'restart' in args:
                count += 1
                if count == 1: raise r.Error('failed')
        self.cmd.side_effect = command
        with self.assertRaises(r.Error): self.execute([self.data])
        self.assertEqual(count, 2)
        self.assertEqual(self.job.config.read_bytes(), self.original)

    def test_killed_switch_recovers_before_network_and_retains_identity(self):
        self.job.stage(self.data)
        self.job.state['phase'] = 'switching'; self.job.save()
        self.job.write_config(self.job.bytes('candidate'))
        fresh = r.Rejoin(self.cfg, self.state, self.user, root_uid=os.getuid()); fresh.load()
        def fail(*args):
            self.assertEqual(fresh.config.read_bytes(), self.original)
            raise r.Error('offline')
        with patch.object(r.common, 'claim_with_recovery', side_effect=fail), self.assertRaises(r.Error): fresh.execute()
        self.assertEqual(fresh.state['secret'], self.job.state['secret'])

    def test_another_hub_cannot_resume_rollback_or_replace_an_unfinished_rejoin(self):
        self.job.stage(self.data)
        self.job.state['phase'] = 'switching'
        self.job.save()
        self.job.write_config(self.job.bytes('candidate'))
        config, journal = self.job.config.read_bytes(), self.job.journal.read_bytes()
        self.cmd.reset_mock()
        for options in ({}, {'rollback': True}, {'new': True}):
            with self.subTest(options=options), patch.object(r.common, 'redeem') as redeem, \
                    patch.object(r.common, 'claim_with_recovery') as claim:
                with self.assertRaises(r.Error):
                    self.job.run('https://other.example.test:8448', **options)
                redeem.assert_not_called()
                claim.assert_not_called()
                self.cmd.assert_not_called()
                self.assertEqual(self.job.config.read_bytes(), config)
                self.assertEqual(self.job.journal.read_bytes(), journal)

    def test_explicit_new_rejoin_uses_only_the_second_hub_after_prior_success(self):
        self.execute([self.data, self.status('2026-09-09T01:00:01Z')])
        old_record = self.job.journal.read_bytes()
        target = 'https://other.example.test:8448'
        report = dict(self.data, hub_url='https://other.example.test:9448')
        with patch('builtins.input', return_value='y'), patch.object(r.getpass, 'getpass', return_value='c'*64), \
                patch.object(r.common, 'claim_with_recovery', return_value=report) as claim, \
                patch.object(r.common, 'redeem', side_effect=[report, dict(report, last_seen_at='2026-09-10T00:00:05Z')]) as redeem:
            self.job.run(target, new=True)
        self.assertEqual([call.args[0] for call in [*claim.call_args_list, *redeem.call_args_list]], [target] * 3)
        self.assertEqual(json.loads(self.job.config.read_bytes())['hub']['url'], report['hub_url'])
        archive, = self.state.glob('rejoin-history-*.json')
        self.assertEqual(archive.read_bytes(), old_record)

    def test_manual_edit_is_never_overwritten(self):
        self.job.config.write_bytes(b'MANUAL')
        with self.assertRaises(r.Error): self.job.execute()
        with self.assertRaises(r.Error): self.job.rollback()
        self.assertEqual(self.job.config.read_bytes(), b'MANUAL')

    def test_symlink_and_hardlink_refusal(self):
        self.job.config.unlink(); self.job.config.symlink_to(self.cfg/'hub.json')
        with self.assertRaises(r.Error): self.job.current()
        self.job.config.unlink(); os.link(self.cfg/'hub.json', self.job.config)
        with self.assertRaises(r.Error): self.job.current()

    def test_explicit_rollback_preserves_previous_inactive_service(self):
        self.job.state['active'] = False
        self.execute([self.data, self.status('2026-09-09T01:00:01Z')])
        self.job.rollback()
        self.assertEqual(self.job.config.read_bytes(), self.original)
        self.cmd.assert_called_with(['/usr/bin/systemctl', 'stop', 'tinyprobe-agent'])
        self.job.archive()
        self.assertTrue((self.state / ('rejoin-history-'+self.job.state['tx']+'.json')).is_file())

    def test_changed_remote_config_cannot_overwrite_candidate(self):
        self.job.stage(self.data)
        with self.assertRaises(r.Error): self.job.stage(dict(self.data, hub_url='https://other.example'))
        self.assertEqual(self.job.config.read_bytes(), self.original)

    def test_invalid_origin_and_dates(self):
        for url in ['http://host', 'https://a@host', 'https://host/path', 'https://host:0', 'https://host\n']:
            with self.assertRaises((r.Error, ValueError)): r.origin(url)
        with self.assertRaises(r.Error): r.seen('2026-09-09T01:00:00')


if __name__ == '__main__': unittest.main()
