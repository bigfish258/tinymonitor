import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec=importlib.util.spec_from_file_location('installer',Path(__file__).with_name('install.py'))
installer=importlib.util.module_from_spec(spec);spec.loader.exec_module(installer)

class InstallerBoundaries(unittest.TestCase):
    def test_install_lock_prevents_second_initializer_and_releases(self):
        with tempfile.TemporaryDirectory() as temp:
            base=Path(temp);fd=installer.acquire_lock(base)
            try:
                with self.assertRaisesRegex(installer.InstallError,'另一个'):installer.acquire_lock(base)
                self.assertFalse((base/'state.json').exists())
            finally:os.close(fd)
            os.close(installer.acquire_lock(base))

    def test_safe_code_replacement_preserves_identity_and_backup(self):
        with tempfile.TemporaryDirectory() as temp,patch.object(installer.os,'fchown'):
            path=Path(temp)/'state.json';state={'code':'a'*64,'secret':'b'*64,'nonce':'c'*64}
            before=json.dumps(state).encode();installer.atomic_write(path,before)
            with patch.object(installer,'redeem',side_effect=[installer.UnclaimedInstallation('unclaimed'),{'agent_id':'same'}]) as redeem,patch('builtins.input',return_value='y'),patch.object(installer.getpass,'getpass',return_value='d'*64):
                self.assertEqual(installer.claim_with_recovery('https://hub.invalid',state,path),{'agent_id':'same'})
                self.assertEqual(redeem.call_count,2)
            self.assertEqual(state['secret'],'b'*64);self.assertEqual(state['nonce'],'c'*64)
            self.assertEqual(json.loads(path.read_bytes())['code'],'d'*64)
            backups=list(Path(temp).glob('state.before-code-*.json'))
            self.assertEqual(len(backups),1);self.assertEqual(backups[0].read_bytes(),before)
            with patch.object(installer,'redeem',side_effect=installer.InstallError('network or revoked')),patch('builtins.input') as prompt:
                with self.assertRaises(installer.InstallError):installer.claim_with_recovery('https://hub.invalid',state,path)
                prompt.assert_not_called()

    def test_durable_write_and_symlink_refusal(self):
        with tempfile.TemporaryDirectory() as temp,patch.object(installer.os,'fchown'):
            base=Path(temp);target=base/'state.json';payload=b'{"secret":"recovery-material"}'
            installer.atomic_write(target,payload)
            self.assertEqual(target.read_bytes(),payload)
            self.assertEqual(target.stat().st_mode&0o777,0o600)
            link=base/'link';link.symlink_to(target)
            with self.assertRaises(installer.InstallError):installer.atomic_write(link,b'overwrite')
            self.assertEqual(target.read_bytes(),payload)

    def test_existing_mismatch_not_overwritten(self):
        with tempfile.TemporaryDirectory() as temp:
            target=Path(temp)/'agent.json';target.write_bytes(b'old config');target.chmod(0o600)
            with self.assertRaises(installer.InstallError):installer.write_owned(target,b'new config',uid=os.getuid(),gid=os.getgid())
            self.assertEqual(target.read_bytes(),b'old config')
            installer.write_owned(target,b'old config',uid=os.getuid(),gid=os.getgid())

    def test_redirect_not_followed(self):
        with self.assertRaises(installer.InstallError):installer.NoRedirect().redirect_request(None,None,302,'',{},'https://evil.invalid')

    def test_claim_failure_does_not_expose_secrets(self):
        state={'code':'a'*64,'secret':'b'*64,'nonce':'c'*64}
        failure=installer.urllib.error.HTTPError('https://hub.invalid',403,'denied',{},io.BytesIO(b'{}'))
        with patch.object(installer.urllib.request,'build_opener') as opener:
            opener.return_value.open.side_effect=failure
            with self.assertRaises(installer.InstallError) as result:installer.redeem('https://hub.invalid',state)
        for value in state.values():self.assertNotIn(value,str(result.exception))

    def test_install_script_has_no_unverified_pipe_execution(self):
        script=Path(__file__).with_name('install.sh.in').read_text()
        self.assertLess(script.index('安装包校验失败'),script.index('python3 "$work/install.py"'))
        self.assertIn('</dev/tty',script)
        self.assertNotIn('curl -k',script)
        self.assertIn('set -euo pipefail',script)

    def test_foreign_install_bundle_stops_before_privilege_or_network_checks(self):
        script = Path(__file__).with_name('install.sh.in').read_text().replace('@@PUBLIC_URL@@', 'https://hub-b.example.test:8444')
        result = subprocess.run(['/bin/bash', '-s', '--', 'https://hub-a.example.test:8443'],
                                input=script, capture_output=True, text=True, env={'PATH': '/nonexistent'})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('安装包与面板的 Hub 地址不一致', result.stderr)

if __name__=='__main__':unittest.main()
