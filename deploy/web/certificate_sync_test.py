import importlib.util
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import call, patch, Mock

spec=importlib.util.spec_from_file_location('sync',Path(__file__).with_name('sync-domain-certificate.py'))
sync=importlib.util.module_from_spec(spec);spec.loader.exec_module(sync)
web_spec=importlib.util.spec_from_file_location('verify',Path(__file__).with_name('verify-certificate.py'))
web=importlib.util.module_from_spec(web_spec);web_spec.loader.exec_module(web)

class CertificateSync(unittest.TestCase):
    def test_web_certificate_uses_recorded_port_and_legacy_default(self):
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            for fields, expected_port in (({}, 8443), ({'port': 18443}, 18443)):
                with self.subTest(port=expected_port):
                    endpoint = {'name': 'probe.example', 'cert_file': 'cert.pem', **fields}
                    (directory / 'certificate-endpoints.json').write_text(json.dumps([endpoint]))
                    with patch.object(web, 'Path', return_value=directory), \
                         patch.object(web.socket, 'create_connection', side_effect=OSError) as connect:
                        with self.assertRaises(OSError):
                            web.verify()
                        connect.assert_called_once_with(('127.0.0.1', expected_port), timeout=5)

    def test_first_install_requires_the_ip_san_trusted_chain_and_48_hours(self):
        openssl = shutil.which('openssl')
        if not openssl or b'-verify_ip' not in subprocess.run(
                [openssl, 'verify', '-help'], stdout=subprocess.PIPE, stderr=subprocess.STDOUT).stdout:
            self.skipTest('需要支持 -verify_ip 的 OpenSSL')
        with tempfile.TemporaryDirectory() as temp:
            source = Path(temp)

            def issue(*args):
                subprocess.run([openssl, *map(str, args)], check=True, capture_output=True)

            root = source / 'root.pem'
            root_key = source / 'root.key'
            issue('req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', 7,
                  '-subj', '/CN=TinyProbe test CA', '-out', root, '-keyout', root_key)
            csr = source / 'leaf.csr'
            issue('req', '-new', '-newkey', 'rsa:2048', '-nodes', '-subj', '/CN=192.0.2.9',
                  '-out', csr, '-keyout', source / 'privkey.pem')
            extensions = source / 'leaf.ext'
            extensions.write_text('subjectAltName=IP:192.0.2.8,DNS:probe.example.test\n'
                                  'extendedKeyUsage=serverAuth\n')
            leaf = source / 'cert.pem'
            chain = source / 'fullchain.pem'

            def sign(days):
                issue('x509', '-req', '-in', csr, '-CA', root, '-CAkey', root_key,
                      '-CAcreateserial', '-days', days, '-extfile', extensions, '-out', leaf)
                chain.write_bytes(leaf.read_bytes() + root.read_bytes())

            sign(6)
            with patch.multiple(sync, OPENSSL=openssl, CA_FILE=root):
                sync.verify_leaf(source, '192.0.2.8')
                sync.verify_leaf(source, 'probe.example.test')
                with self.assertRaises(subprocess.CalledProcessError):
                    sync.verify_leaf(source, '192.0.2.9')
                with patch.object(sync, 'CA_FILE', leaf), self.assertRaises(subprocess.CalledProcessError):
                    sync.verify_leaf(source, '192.0.2.8')
                sign(1)
                with self.assertRaises(subprocess.CalledProcessError):
                    sync.verify_leaf(source, '192.0.2.8')

    def test_readiness_retries(self):
        with patch.object(sync,'served_fingerprint',side_effect=[OSError(), 'old','new']) as served,patch.object(sync.time,'sleep') as sleep:
            sync.wait_fingerprint('probe.example', 19443, 'new', 3)
            self.assertEqual(served.call_args_list, [call('probe.example', 19443)] * 3)
            self.assertEqual(sleep.call_count,2)

    def test_interrupted_publish_can_rollback_next_process(self):
        with tempfile.TemporaryDirectory() as temp:
            base=Path(temp);sync.switch_pointer(base,'old','last-good');sync.switch_pointer(base,'new')
            restart=Mock(side_effect=[RuntimeError('startup failed'),None])
            with patch.object(sync,'served_fingerprint',side_effect=OSError()),patch.object(sync,'wait_fingerprint') as wait:
                with self.assertRaises(RuntimeError):sync.activate_pair(base,'probe.example',19443,'new',restart)
                wait.assert_called_once_with('probe.example',19443,'old')
            self.assertEqual((base/'current').readlink(),Path('old'));self.assertEqual((base/'last-good').readlink(),Path('old'))

    def test_last_good_only_promoted_after_readiness(self):
        with tempfile.TemporaryDirectory() as temp:
            base=Path(temp);sync.switch_pointer(base,'old','last-good');restart=Mock()
            with patch.object(sync,'served_fingerprint',return_value='old'),patch.object(sync,'wait_fingerprint'):
                sync.activate_pair(base,'probe.example',9443,'new',restart)
            restart.assert_called_once();self.assertEqual((base/'last-good').readlink(),Path('new'))

    def test_renewal_rejects_invalid_certificate_before_web_reload(self):
        script = Path(__file__).with_name('reload-certificate.sh').read_text()
        with tempfile.TemporaryDirectory() as temp:
            config = Path(temp) / 'certificate.json'
            config.touch()
            script = script.replace('/etc/tinyprobe-web/domain-certificate.json', str(config))
            commands = ('python3() { printf "%s\\n" "$1"; return 1; }\n'
                        'systemctl() { printf "reload\\n"; }\n')
            result = subprocess.run(['/bin/sh', '-c', commands + script],
                                    capture_output=True, text=True, check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout.splitlines(), ['/etc/tinyprobe-web/sync-domain-certificate.py'])

if __name__=='__main__':unittest.main()
