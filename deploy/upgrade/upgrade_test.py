"""本地事务验证：真实临时文件，模拟 systemd／进程，不操作现有服务。"""
import contextlib
import copy
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parent))
import upgrade as u


class UpgradeTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='tinyprobe-upgrade-test-')
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.bundle = self.root / 'bundle'; self.bundle.mkdir()
        self.directory = self.root / 'state'; self.directory.mkdir(mode=0o700)
        self.binary = self.root / 'tinyprobe-agent'
        self.binary.write_bytes(b'previous-agent'); self.binary.chmod(0o755)
        self.original = self.binary.read_bytes()
        self.target = b'fixed-agent'
        for name in u.FILES:
            (self.bundle / name).write_bytes(self.target if name.startswith('agent-') else name.encode())
        manifest = {'version': u.VERSION, 'files': {
            name: {'size': (self.bundle / name).stat().st_size,
                   'sha256': u.digest((self.bundle / name).read_bytes())} for name in u.FILES}}
        (self.bundle / 'manifest.json').write_text(json.dumps(manifest))
        self.config = self.root / 'agent.json'
        self.config.write_text(json.dumps({'agent_id': 'same-node', 'targets': ['same-target'],
                                          'hub': {'url': 'https://same-hub'}}))
        self.paths = [self.config]
        for name in ['agent.key', 'hub-ca.pem', 'agent.service', 'install-state.json']:
            path = self.root / name; path.write_bytes(b'keep-' + name.encode()); path.chmod(0o600)
            self.paths.append(path)
        self.kept = {path: path.read_bytes() for path in self.paths}
        self.info = {'User': 'tinyprobe', 'Group': 'tinyprobe', 'ActiveState': 'active',
                     'MainPID': '101', 'InvocationID': 'a' * 32, 'ExecStart': 'fixed-arguments',
                     'ExecStartPre': 'fixed-validation', 'FragmentPath': str(self.paths[3]),
                     'DropInPaths': '', 'EnvironmentFiles': ''}
        self.restarts = 0
        self.fail_validate = False
        self.fail_restarts = set()
        self.accepted = True
        self.output = io.StringIO()
        self.addCleanup(patch.stopall)
        self.notice = patch.object(u.common, 'persist_agent_notice').start()
        patch.object(u.common.os, 'fchown').start()
        actual_regular, actual_signature = u.regular, u.signature

        def regular(path, owner=None):
            return actual_regular(path, os.getuid() if owner == 0 else owner)

        def signature(path):
            result = actual_signature(path)
            # 文件仍由本机测试用户拥有；只模拟部署时的 root 元数据。
            return [0, 0, result[2], result[3]]

        patch.object(u, 'regular', side_effect=regular).start()
        patch.object(u, 'signature', side_effect=signature).start()
        patch.object(u, 'service', side_effect=lambda: copy.deepcopy(self.info)).start()
        self.commands = patch.object(u, 'command', side_effect=self.command).start()
        patch.object(u.Upgrade, 'running', autospec=True, side_effect=self.running).start()
        patch.object(u.time, 'sleep').start()
        patch.object(sys, 'stdout', self.output).start()
        self.job = self.new_job()
        self.protected = {str(path): u.signature(path) for path in self.paths}

    def new_job(self):
        return u.Upgrade(self.bundle, self.binary, self.config, self.directory)

    def running(self, job, expected):
        if self.info['ActiveState'] != 'active' or u.digest(self.binary.read_bytes()) != expected:
            raise u.Error('simulated process mismatch')
        return self.info['MainPID'], self.info['InvocationID']

    def log(self, pid=None, invocation=None):
        return json.dumps({'_PID': pid or self.info['MainPID'],
                           '_SYSTEMD_INVOCATION_ID': invocation or self.info['InvocationID'],
                           'MESSAGE': json.dumps({'component': 'agent', 'event': 'first_upload_accepted',
                                                  'batch_id': 'accepted-batch'})})

    def command(self, argv):
        if argv[0] == '/usr/sbin/runuser':
            if self.fail_validate:
                raise u.Error('simulated invalid candidate')
            return ''
        if argv[:2] == ['/usr/bin/systemctl', 'restart']:
            self.restarts += 1
            if self.restarts in self.fail_restarts:
                raise u.Error('simulated restart failure')
            self.info.update(ActiveState='active', MainPID=str(101 + self.restarts),
                             InvocationID=format(self.restarts + 10, '032x'))
            return ''
        if argv[0] == '/usr/bin/journalctl':
            return self.log() if self.accepted else ''
        raise AssertionError('unexpected command: ' + repr(argv))

    def execute(self, job=None):
        (job or self.job).execute('amd64', self.protected, copy.deepcopy(self.info))

    def assert_kept(self):
        self.assertEqual({path: path.read_bytes() for path in self.paths}, self.kept)

    def test_success_and_repeat_preserve_identity_without_second_restart(self):
        self.execute()
        self.assertEqual(self.binary.read_bytes(), self.target)
        self.assertEqual(self.job.backup.read_bytes(), self.original)
        self.assertEqual(self.job.state['phase'], 'complete')
        identity = self.info['MainPID'], self.info['InvocationID']
        self.execute(self.new_job())
        self.assertEqual(self.restarts, 1)
        self.assertEqual(self.notice.call_count, 2)
        self.assertEqual((self.info['MainPID'], self.info['InvocationID']), identity)
        self.assert_kept()

    def test_validation_failure_never_stops_or_replaces_old_agent(self):
        self.fail_validate = True
        with self.assertRaises(u.Error): self.execute()
        self.assertEqual(self.binary.read_bytes(), self.original)
        self.assertEqual(self.restarts, 0)
        self.assertEqual(self.job.state['phase'], 'prepared')
        self.assert_kept()

    def test_failed_restart_restores_previous_binary(self):
        self.fail_restarts = {1}
        with self.assertRaisesRegex(u.Error, '已恢复旧程序'): self.execute()
        self.assertEqual(self.restarts, 2)
        self.assertEqual(self.binary.read_bytes(), self.original)
        self.assertEqual(self.job.state['phase'], 'rolled_back')
        self.assert_kept()

    def test_missing_ack_rolls_back_and_does_not_print_success(self):
        self.accepted = False
        with patch.object(u.time, 'monotonic', side_effect=[0, 0, 100, 100]), \
                self.assertRaisesRegex(u.Error, '已恢复旧程序'):
            self.execute()
        self.assertEqual(self.binary.read_bytes(), self.original)
        self.assertEqual(self.restarts, 2)
        self.assertNotIn('✅', self.output.getvalue())

    def test_rollback_failure_keeps_recovery_record_and_reports_it(self):
        self.fail_restarts = {1, 2}
        with self.assertRaisesRegex(u.Error, '自动回退未完成'): self.execute()
        self.assertEqual(self.job.state['phase'], 'rollback_pending')
        self.assertTrue(self.job.backup.is_file())
        self.assertNotIn('✅', self.output.getvalue())

    def test_interrupted_switch_is_restored_before_a_new_attempt(self):
        before = u.signature(self.binary)
        u.common.atomic_write(self.job.backup, self.original)
        self.job.state = dict(version=u.VERSION, target=u.digest(self.target), before=before,
                              protected=self.protected, service=u.service_signature(self.info))
        self.job.save('switching')
        u.common.atomic_write(self.binary, self.target, 0o755)
        self.info['ActiveState'] = 'failed'
        self.execute(self.new_job())
        self.assertEqual(self.restarts, 2)
        self.assertEqual(self.binary.read_bytes(), self.target)
        self.assertEqual(json.loads(self.job.journal.read_bytes())['phase'], 'complete')
        self.assert_kept()

    def test_manual_config_or_binary_changes_are_never_overwritten(self):
        self.execute()
        self.config.write_bytes(b'admin-edited-config')
        with self.assertRaises(u.Error): self.execute(self.new_job())
        self.assertEqual(self.config.read_bytes(), b'admin-edited-config')
        self.config.write_bytes(self.kept[self.config])
        self.binary.write_bytes(b'admin-edited-agent')
        with self.assertRaises(u.Error): self.execute(self.new_job())
        self.assertEqual(self.binary.read_bytes(), b'admin-edited-agent')
        self.assertEqual(self.restarts, 1)

    def test_newly_observed_config_or_metadata_cannot_replace_recorded_baseline(self):
        self.execute()
        for change in ['content', 'mode', 'service']:
            with self.subTest(change=change):
                original_mode = self.config.stat().st_mode & 0o777
                original_start = self.info['ExecStart']
                if change == 'content': self.config.write_bytes(b'newly-observed-config')
                elif change == 'mode': self.config.chmod(0o600)
                else: self.info['ExecStart'] = 'different-service-arguments'
                fresh_observation = {str(path): u.signature(path) for path in self.paths}
                with self.assertRaises(u.Error):
                    self.new_job().execute('amd64', fresh_observation, copy.deepcopy(self.info))
                self.assertEqual(self.restarts, 1)
                self.config.write_bytes(self.kept[self.config]); self.config.chmod(original_mode)
                self.info['ExecStart'] = original_start

    def test_preexisting_candidate_symlink_is_not_overwritten(self):
        self.job.candidate.symlink_to(self.config)
        with self.assertRaises(u.Error): self.execute()
        self.assertTrue(self.job.candidate.is_symlink())
        self.assert_kept()
        self.assertEqual(self.restarts, 0)

    def test_bundle_uses_selected_arch_and_rejects_corruption_before_service_calls(self):
        (self.bundle / 'agent-linux-arm64').unlink()
        u.verify_bundle(self.bundle, 'amd64')
        (self.bundle / 'agent-linux-amd64').write_bytes(b'bad-download')
        with self.assertRaises(u.Error): u.verify_bundle(self.bundle, 'amd64')
        self.commands.assert_not_called()
        self.assertEqual(self.binary.read_bytes(), self.original)
        self.assertFalse(self.job.journal.exists())

    def test_confirm_rejects_old_invocation_and_old_pid(self):
        for pid, invocation in [('999', self.info['InvocationID']), (self.info['MainPID'], 'b' * 32)]:
            with self.subTest(pid=pid, invocation=invocation):
                self.commands.side_effect = None
                self.commands.return_value = self.log(pid, invocation)
                with self.assertRaisesRegex(u.Error, '未在期限内'):
                    self.job.confirm(u.digest(self.original), timeout=0)
                arguments = self.commands.call_args.args[0]
                self.assertIn('_PID=' + self.info['MainPID'], arguments)
                self.assertIn('_SYSTEMD_INVOCATION_ID=' + self.info['InvocationID'], arguments)

    def test_confirm_requires_process_unchanged_after_receipt(self):
        identities = [('101', 'a' * 32), ('101', 'a' * 32), ('102', 'b' * 32)]
        with patch.object(self.job, 'running', side_effect=identities), \
                self.assertRaisesRegex(u.Error, '已更换进程'):
            self.job.confirm(u.digest(self.original))

    def test_restart_can_wait_for_initial_exec_before_confirming_ack(self):
        attempts = 0
        def running(expected):
            nonlocal attempts
            attempts += 1
            if attempts == 1:
                raise u.Error('child has not executed Agent yet')
            return self.running(self.job, expected)
        with patch.object(self.job, 'running', side_effect=running), \
                patch.object(u.time, 'monotonic', return_value=0):
            self.execute()
        self.assertEqual(attempts, 4)
        self.assertEqual(self.job.state['phase'], 'complete')
        self.assertEqual(self.restarts, 1)
        self.assert_kept()

    def test_initial_exec_timeout_does_not_accept_service_active_alone(self):
        with patch.object(self.job, 'running', side_effect=u.Error('not the expected executable')), \
                patch.object(u.time, 'monotonic', side_effect=[0, 10]), \
                self.assertRaisesRegex(u.Error, 'not the expected executable'):
            self.job.confirm(u.digest(self.original))
        self.commands.assert_not_called()

    def test_rollback_also_waits_for_previous_agent_to_exec(self):
        self.fail_restarts = {1}
        attempts = 0
        def running(expected):
            nonlocal attempts
            attempts += 1
            if attempts == 1:
                raise u.Error('rollback child has not executed old Agent yet')
            return self.running(self.job, expected)
        with patch.object(self.job, 'running', side_effect=running), \
                patch.object(u.time, 'monotonic', return_value=0), \
                self.assertRaisesRegex(u.Error, '已恢复旧程序'):
            self.execute()
        self.assertEqual(attempts, 2)
        self.assertEqual(self.job.state['phase'], 'rolled_back')
        self.assertEqual(self.binary.read_bytes(), self.original)

    def test_service_signature_ignores_execution_history_but_not_arguments(self):
        first = dict(self.info, ExecStart='{ path=/usr/local/bin/tinyprobe-agent ; '
                     'argv[]=/usr/local/bin/tinyprobe-agent run --config /etc/tinyprobe/agent.json --skip-routes ; '
                     'ignore_errors=no ; start_time=[Wed 2026-10-21 22:00:00 CST] ; stop_time=[n/a] ; '
                     'pid=101 ; code=(null) ; status=0/0 }')
        restarted = dict(first, MainPID='102', InvocationID='b' * 32,
                         ExecStart=first['ExecStart'].replace('22:00:00', '22:01:00').replace('pid=101', 'pid=102'))
        self.assertEqual(u.service_signature(first), u.service_signature(restarted))
        changed = dict(restarted, ExecStart=restarted['ExecStart'].replace(' --skip-routes', ''))
        self.assertNotEqual(u.service_signature(first), u.service_signature(changed))

    def test_installer_lock_rejects_parallel_upgrade(self):
        first = u.common.acquire_lock(self.directory)
        try:
            with self.assertRaises(u.common.InstallError):
                u.common.acquire_lock(self.directory)
        finally:
            os.close(first)


if __name__ == '__main__':
    unittest.main()
