"""网页登录配置只在显式启用时替换 Basic Auth。"""
from pathlib import Path
import subprocess
import tempfile
import unittest
import sys

SCRIPT = Path(__file__).with_name('render-nginx.py')

class WebLoginProxyTest(unittest.TestCase):
    def test_opt_in_and_machine_boundary(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            base = [sys.executable, str(SCRIPT), '--domain', 'probe.example', '--domain-only', '--speedtest']
            subprocess.run(base + ['--output', str(root / 'legacy')], check=True, capture_output=True)
            subprocess.run(base + ['--web-login', '--output', str(root / 'session')], check=True, capture_output=True)
            legacy = (root / 'legacy/nginx.conf').read_text()
            config = (root / 'session/nginx.conf').read_text()
            self.assertIn('auth_basic "tinymonitor private dashboard";', legacy)
            self.assertNotIn('auth_basic "tinymonitor private dashboard";', config)
            self.assertIn('proxy_set_header Cookie $http_cookie;', config)
            self.assertIn('include /etc/tinyprobe-web/browser-proxy.conf;', config)
            self.assertIn('proxy_set_header Cookie $http_cookie;', (root / 'session/browser-proxy.conf').read_text())
            self.assertIn('proxy_set_header Cookie "";', (root / 'session/enrollment-proxy.conf').read_text())
            self.assertIn('proxy_set_header Authorization $http_authorization;', (root / 'session/speedtest-mac-proxy.conf').read_text())
            self.assertIn('include /etc/tinyprobe-web/management-header.conf;', config)
            for path in ('claim', 'mac', 'worker'):
                self.assertIn('location = /api/speedtest/v1/' + path + ' {\n            auth_basic off;', config)

    def test_refuses_ambiguous_origin(self):
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run([sys.executable, str(SCRIPT), '--domain', 'probe.example', '--web-login', '--output', str(Path(directory) / 'out')], capture_output=True)
            self.assertNotEqual(result.returncode, 0)

    def test_custom_port_applies_to_each_public_listener(self):
        cases = [
            ('203.0.113.21', '18443', ['--domain-only', '--web-login'], ['listen 18443 ssl default_server;']),
            ('probe.example', '443', [], ['listen 443 ssl default_server;', 'listen 443 ssl;']),
        ]
        with tempfile.TemporaryDirectory() as directory:
            for host, port, options, expected in cases:
                with self.subTest(host=host, port=port):
                    out = Path(directory) / host
                    subprocess.run([sys.executable, str(SCRIPT), '--domain', host, '--web-port', port,
                                    '--output', str(out), *options], check=True, capture_output=True)
                    config = (out / 'nginx.conf').read_text()
                    listeners = [line.strip() for line in config.splitlines() if line.strip().startswith('listen ')]
                    self.assertEqual(listeners, expected)
                    self.assertIn('proxy_pass http://127.0.0.1:4312;', config)

if __name__ == '__main__':
    unittest.main()
