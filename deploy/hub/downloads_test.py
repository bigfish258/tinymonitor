import base64
import hashlib
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parent))
import downloads as d


class DownloadsTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name); self.bundle = self.root/'bundle'; self.bundle.mkdir()
        self.files = ('hub-install.sh.in', 'agent-rejoin.py', 'agent-install.py', 'agent-rejoin.sh.in')
        repo = Path(__file__).resolve().parents[2]
        for name, source in [('hub-install.sh.in','deploy/hub/install.sh.in'),('agent-rejoin.py','deploy/enroll/rejoin.py'),
                             ('agent-install.py','deploy/enroll/install.py'),('agent-rejoin.sh.in','deploy/enroll/rejoin.sh.in')]:
            (self.bundle/name).write_bytes((repo/source).read_bytes())
        (self.bundle/'manifest.json').write_text('{}')
        self.web = self.root/'nginx.conf'
        self.original = b'''events {}\nhttp {
    server {
        listen 8443 ssl;
        server_name probe.example.com;
        auth_basic_user_file /etc/tinyprobe-web/dashboard.htpasswd;
        location /api/admin/ { include /etc/tinyprobe-web/management-header.conf; }
        location / { proxy_pass http://127.0.0.1:4312; }
    }
}
'''.replace(b'/etc/tinyprobe-web',str(self.root).encode())
        self.web.write_bytes(self.original); self.web.chmod(0o644)
        self.state = self.root/'state'; self.state.mkdir(mode=0o700)
        self.hub, self.rejoin = self.root/'hub/v2', self.root/'rejoin/v1'
        self.addCleanup(patch.stopall)
        patch.multiple(d,WEB=self.web,STATE=self.state,HUB=self.hub,REJOIN=self.rejoin).start()
        patch.object(d.os,'fchown').start()
        self.run = patch.object(d,'run',return_value='').start()
        self.verify_patch = patch.object(d,'verify')
        self.verify = self.verify_patch.start()

    def update(self): d.apply_update(self.bundle,'https://probe.example.com:8443',self.files,'digest')

    def test_domain_render_is_self_contained_and_hashes_match(self):
        for domain, port in [('probe.example.com', 8443), ('second.example.net', 10443)]:
            origin = f'https://{domain}:{port}'
            config = {'enrollment': {'public_url': origin, 'hub_url': f'https://{domain}:9443'}}
            hub,rejoin = d.render_files(self.bundle,d.configured_origin(config,domain),self.files)
            for data in [hub['install.sh'],hub['update-downloads.sh'],rejoin['rejoin.sh']]:
                self.assertNotIn(b'@@',data)
                self.assertIn(origin.encode(),data)
            self.assertIn(f"base='{origin}/agent-rejoin/v1'".encode(),rejoin['rejoin.sh'])
            self.assertEqual(rejoin['rejoin.py'],(self.bundle/'agent-rejoin.py').read_bytes())
            self.assertIn(b'python3 "$work/downloads.py"',hub['update-downloads.sh'])
            self.assertIn(b'python3 "$work/install.py"',hub['install.sh'])
            manifest=json.loads(rejoin['manifest.json'])
            for name in ['install.py','rejoin.py']:
                digest=hashlib.sha256(rejoin[name]).hexdigest()
                self.assertEqual(manifest['files'][name]['sha256'],digest)
                self.assertIn(digest.encode(),rejoin['rejoin.sh'])

    def test_nginx_insertion_preserves_all_original_bytes(self):
        origin='https://probe.example.com:8443'
        result=d.augment(self.original,origin,self.files)
        self.assertEqual(result.replace(d.locations(self.files).encode(),b''),self.original)
        for source in [result,self.original.replace(b'    server {',b'    server {\n    server {'),
                       self.original.replace(b'server_name probe.example.com;',b'server_name other.example.com;'),
                       self.original.replace(b'listen 8443 ssl;', b'listen 443 ssl;')]:
            with self.assertRaises(d.Error): d.augment(source,origin,self.files)

    def test_downloads_reject_wrong_certificate_or_invalid_public_url(self):
        for value in [None, 'https://other.example.net:8443', 'http://probe.example.com:8443',
                      'https://probe.example.com:8443/', 'https://user@probe.example.com:8443',
                      'https://probe.example.com:65536']:
            with self.subTest(url=value), self.assertRaises(d.Error):
                d.configured_origin({'enrollment': {'public_url': value}}, 'probe.example.com')

    def test_ip_site_requires_web_login_and_preserves_its_proxy_rules(self):
        address = '203.0.113.40'
        origin = 'https://' + address + ':8443'
        site = self.original.decode().replace('probe.example.com', address)
        site = site.replace('auth_basic_user_file ' + str(self.root/'dashboard.htpasswd') + ';',
                            d.WEB_LOGIN_MARKERS[0])
        browser_include = 'include ' + str(self.root/'browser-proxy.conf') + ';'
        site = site.replace('location /api/admin/ {', 'location /api/admin/ { ' + browser_include)
        site = site.replace('location / {', 'location / { proxy_set_header Cookie $http_cookie;')
        self.assertEqual(d.configured_origin({'enrollment': {'public_url': origin}}, address), origin)
        with self.assertRaises(d.Error):
            d.augment(site.replace(browser_include, '').encode(), origin, self.files)
        original = site.encode()
        candidate = d.augment(original, origin, self.files)
        self.assertEqual(candidate.replace(d.locations(self.files).encode(), b''), original)

        self.web.write_bytes(candidate)
        self.verify_patch.stop()
        replies = {
            '/': (303, b'', {'Location': '/login?next=%2F'}),
            '/login': (200, b'login', {}),
            '/api/admin/v1/nodes': (401, b'', {}),
            '/agent-rejoin/v1/state.json': (401, b'', {}),
            '/hub-install/v2/state.json': (401, b'', {}),
            '/agent-rejoin/v1/rejoin.sh': (200, b'payload', {}),
        }
        seen = set()

        class HTTPSConnection:
            def __init__(self, host, port, *, context):
                assert (host, port) == (address, 8443)

            def request(self, method, path):
                assert method == 'GET'
                self.path = path
                seen.add(path)

            def getresponse(self):
                status, body, headers = replies[self.path]
                return SimpleNamespace(status=status, read=lambda _: body, getheader=headers.get)

            def close(self):
                pass

        with patch.object(d.http.client, 'HTTPSConnection', HTTPSConnection), patch.object(d.time, 'sleep'):
            d.verify(origin, {}, {'rejoin.sh': b'payload'})
            self.assertEqual(seen, set(replies))
            replies['/hub-install/v2/state.json'] = (200, b'private', {})
            with self.assertRaises(d.Error):
                d.verify(origin, {}, {'rejoin.sh': b'payload'})

    def test_success_repeat_keeps_original_and_no_application_commands(self):
        self.update(); candidate=self.web.read_bytes()
        self.assertEqual(json.loads((self.state/'state.json').read_bytes())['phase'],'complete')
        self.update(); self.assertEqual(self.web.read_bytes(),candidate)
        commands=[call.args[0] for call in self.run.call_args_list]
        self.assertEqual(commands,[['/usr/sbin/nginx','-t','-c',str(self.state/'candidate.conf')],['systemctl','reload','tinyprobe-web']])
        record=json.loads((self.state/'state.json').read_bytes())
        self.assertEqual(base64.b64decode(record['before']),self.original)

    def test_verify_failure_rolls_back(self):
        self.verify.side_effect=d.Error('bad download')
        with self.assertRaises(d.Error): self.update()
        self.assertEqual(self.web.read_bytes(),self.original)
        self.assertEqual(json.loads((self.state/'state.json').read_bytes())['phase'],'prepared')

    def test_fresh_v2_without_update_journal_is_verified_read_only(self):
        origin='https://probe.example.com:8443'
        hub,rejoin=d.render_files(self.bundle,origin,self.files)
        d.publish_files(self.hub,hub);d.publish_files(self.rejoin,rejoin)
        self.web.write_bytes(d.augment(self.original,origin,self.files))
        self.update();self.update()
        self.run.assert_not_called();self.assertEqual(self.verify.call_count,2)
        self.assertFalse((self.state/'state.json').exists())
        (self.rejoin/'rejoin.sh').write_bytes(b'tampered')
        with self.assertRaises(d.Error):self.update()

    def test_failed_rollback_is_resumed_before_next_attempt(self):
        count=0
        def run(argv):
            nonlocal count
            if argv[0]=='systemctl':
                count+=1
                if count<=2: raise d.Error('reload failure')
        self.run.side_effect=run
        with self.assertRaises(d.Error): self.update()
        self.assertEqual(json.loads((self.state/'state.json').read_bytes())['phase'],'rollback_pending')
        self.update(); self.assertEqual(json.loads((self.state/'state.json').read_bytes())['phase'],'complete')

    def test_interrupt_after_switch_restores_original(self):
        self.verify.side_effect=KeyboardInterrupt()
        with self.assertRaises(KeyboardInterrupt): self.update()
        self.assertEqual(self.web.read_bytes(),self.original)

    def test_manual_change_is_never_overwritten(self):
        self.update(); self.web.write_bytes(b'manual edits')
        with self.assertRaises(d.Error): self.update()
        self.assertEqual(self.web.read_bytes(),b'manual edits')

    def test_fixed_file_conflicts_and_symlinks_are_refused(self):
        self.hub.parent.mkdir(); self.hub.mkdir(); file=self.hub/'install.sh'; file.write_bytes(b'conflict'); file.chmod(0o644)
        with self.assertRaises(d.Error): self.update()
        self.assertEqual(file.read_bytes(),b'conflict'); self.assertEqual(self.web.read_bytes(),self.original)
        file.unlink(); file.symlink_to(self.web)
        with self.assertRaises(d.Error): self.update()
        self.assertEqual(self.web.read_bytes(),self.original)

    def test_crash_after_switch_recovers_and_retries(self):
        self.update(); record=json.loads((self.state/'state.json').read_bytes()); record['phase']='switched'
        (self.state/'state.json').write_text(json.dumps(record))
        self.run.reset_mock(); self.update()
        self.assertEqual(self.run.call_args_list[0].args[0],['systemctl','reload','tinyprobe-web'])
        self.assertEqual(json.loads((self.state/'state.json').read_bytes())['phase'],'complete')


if __name__=='__main__':unittest.main()
