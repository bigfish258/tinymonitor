import base64
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import urlsplit

SPEC = importlib.util.spec_from_file_location('tested_upgrade_publish', Path(__file__).with_name('publish.py'))
p = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(p)


class PublishTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.bundle = self.root / 'bundle'; self.bundle.mkdir()
        for name in ('upgrade.py', 'common.py', 'THIRD_PARTY_NOTICES', 'agent-linux-amd64', 'agent-linux-arm64'):
            (self.bundle / name).write_bytes(('fixed-' + name).encode())
        manifest = {'version': p.RELEASE, 'files': {f.name: {'size': f.stat().st_size, 'sha256': hashlib.sha256(f.read_bytes()).hexdigest()} for f in self.bundle.iterdir()}}
        raw = json.dumps(manifest).encode(); (self.bundle / 'manifest.json').write_bytes(raw)
        self.endpoint = urlsplit('https://hub-a.example.test:8443')
        template = Path(__file__).with_name('upgrade.sh.in').read_text()
        script = template.replace('@@PUBLIC_URL@@', self.endpoint.geturl()).replace('@@MANIFEST_SHA@@', hashlib.sha256(raw).hexdigest())
        (self.bundle / 'upgrade.sh').write_text(script)
        self.values, self.digest = p.bundle_files(self.bundle, self.endpoint)
        self.web = self.root / 'nginx.conf'
        self.original = b'''events {}\nhttp {
    server {
        listen 8443 ssl;
        server_name hub-a.example.test;
        # Hub web_login checks all browser pages and APIs.
        location = /old-fixed-download { alias /opt/old; }
        location / {
            proxy_set_header Cookie $http_cookie;
            proxy_pass http://127.0.0.1:4312;
        }
    }
}
'''
        self.web.write_bytes(self.original)
        self.state = self.root / 'state'; self.state.mkdir(mode=0o700)
        self.dest = self.root / 'release'; self.dest.mkdir(mode=0o755)
        self.addCleanup(patch.stopall)
        patch.multiple(p, WEB=self.web, STATE=self.state, DEST=self.dest).start()
        self.run = patch.object(p, 'run', return_value='').start()
        self.verify = patch.object(p, 'verify').start()

    def publish(self): p.publish(self.values, self.digest, self.endpoint)

    def test_new_download_directory_is_readable_with_private_umask(self):
        target = self.root / 'downloads'
        previous = os.umask(0o077)
        try:
            p.ensure_directory(target, 0o755)
        finally:
            os.umask(previous)
        self.assertEqual(target.stat().st_mode & 0o777, 0o755)
        target.chmod(0o700)
        with self.assertRaises(p.Error):
            p.ensure_directory(target, 0o755)
        self.assertEqual(target.stat().st_mode & 0o777, 0o700)

    def test_bundle_from_other_hub_is_rejected_before_publication(self):
        template = Path(__file__).with_name('upgrade.sh.in').read_text()
        config = self.root / 'hub.json'
        hubs = ('https://hub-a.example.test:8443', 'https://hub-b.example.test:9444')
        for public_url, other_url in (hubs, hubs[::-1]):
            with self.subTest(public_url=public_url):
                config.write_text(json.dumps({'enrollment': {'public_url': public_url}}))
                endpoint = p.read_public_origin(config)
                bootstrap = template.replace('@@PUBLIC_URL@@', public_url).replace('@@MANIFEST_SHA@@', self.digest)
                (self.bundle / 'upgrade.sh').write_text(bootstrap)
                self.assertEqual(p.bundle_files(self.bundle, endpoint)[1], self.digest)
                (self.bundle / 'upgrade.sh').write_text(bootstrap.replace(public_url, other_url))
                with self.assertRaises(p.Error):
                    p.bundle_files(self.bundle, endpoint)
                (self.bundle / 'upgrade.sh').write_text(bootstrap.replace(public_url, public_url.rsplit(':', 1)[0] + ':443'))
                with self.assertRaises(p.Error):
                    p.bundle_files(self.bundle, endpoint)
                self.assertEqual(self.web.read_bytes(), self.original)
                self.run.assert_not_called()

    def test_bundle_is_fixed_and_tampering_rejected(self):
        self.assertEqual(set(self.values), set(p.NAMES))
        (self.bundle / 'common.py').write_bytes(b'bad')
        with self.assertRaises(p.Error): p.bundle_files(self.bundle, self.endpoint)
        (self.bundle / 'common.py').write_bytes(self.values['common.py'])
        (self.bundle / 'private.key').write_bytes(b'must not publish')
        with self.assertRaises(p.Error): p.bundle_files(self.bundle, self.endpoint)

    def test_unknown_manifest_names_or_bootstrap_digest_rejected(self):
        manifest = json.loads(self.values['manifest.json']); manifest['files']['state.json'] = {'size': 0, 'sha256': '0' * 64}
        (self.bundle / 'manifest.json').write_text(json.dumps(manifest))
        with self.assertRaises(p.Error): p.bundle_files(self.bundle, self.endpoint)
        (self.bundle / 'manifest.json').write_bytes(self.values['manifest.json'])
        (self.bundle / 'upgrade.sh').write_bytes(b'no pinned manifest')
        with self.assertRaises(p.Error): p.bundle_files(self.bundle, self.endpoint)

    def test_publication_only_adds_exact_allowlist_and_repeat_does_not_reload(self):
        self.publish(); candidate = self.web.read_bytes()
        self.assertEqual(candidate.replace(p.block(), b''), self.original)
        self.assertEqual(candidate.count(b'location = /agent-upgrade/'), len(p.NAMES))
        self.assertNotIn(b'location ^~ /agent-upgrade/', candidate)
        self.assertIn(b'limit_except GET { deny all; }', candidate)
        self.assertEqual(self.run.call_args_list[-1].args[0], ['systemctl', 'reload', 'tinyprobe-web'])
        self.run.reset_mock(); self.publish(); self.run.assert_not_called()
        self.assertEqual(self.web.read_bytes(), candidate)
        self.assertEqual({f.name: f.read_bytes() for f in self.dest.iterdir()}, self.values)
        self.assertEqual((self.state / 'state.json').stat().st_mode & 0o777, 0o600)

    def test_live_login_marker_is_accepted_without_rewriting_configuration(self):
        live = self.original.replace(b'# Hub web_login checks all browser pages and APIs.',
                                     b'# Browser authentication is handled by Hub web_login.')
        self.assertEqual(p.augment(live, self.endpoint).replace(p.block(), b''), live)
        with self.assertRaises(p.Error):
            p.augment(live.replace(b'proxy_set_header Cookie $http_cookie;', b'proxy_set_header Cookie "";'), self.endpoint)
        with self.assertRaises(p.Error):
            p.augment(live.replace(b'listen 8443 ', b'listen 9444 '), self.endpoint)

    def test_verify_failure_rolls_back_and_preserves_original(self):
        self.verify.side_effect = p.Error('bad download')
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual(self.web.read_bytes(), self.original)
        self.assertEqual(json.loads((self.state / 'state.json').read_bytes())['phase'], 'prepared')
        self.assertEqual(self.run.call_args_list[-1].args[0], ['systemctl', 'reload', 'tinyprobe-web'])

    def test_validation_failure_never_switches_web(self):
        self.run.side_effect = p.Error('bad nginx')
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual(self.web.read_bytes(), self.original)
        self.assertEqual(self.run.call_count, 1)

    def test_changed_back_during_verification_is_not_marked_complete(self):
        self.verify.side_effect = lambda *_: self.web.write_bytes(self.original)
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual(self.web.read_bytes(), self.original)
        self.assertEqual(json.loads((self.state / 'state.json').read_bytes())['phase'], 'prepared')

    def test_interrupt_after_switch_rolls_back(self):
        self.verify.side_effect = KeyboardInterrupt()
        with self.assertRaises(KeyboardInterrupt): self.publish()
        self.assertEqual(self.web.read_bytes(), self.original)

    def test_interrupted_switch_is_recovered_before_new_validation(self):
        self.publish()
        journal = json.loads((self.state / 'state.json').read_bytes()); journal['phase'] = 'switching'
        (self.state / 'state.json').write_text(json.dumps(journal))
        self.run.reset_mock(); self.publish()
        self.assertEqual(self.run.call_args_list[0].args[0], ['systemctl', 'reload', 'tinyprobe-web'])
        self.assertEqual(json.loads((self.state / 'state.json').read_bytes())['phase'], 'complete')

    def test_failed_rollback_is_resumable(self):
        self.verify.side_effect = p.Error('verification failed')
        def run(argv):
            if argv == ['systemctl', 'reload', 'tinyprobe-web']: raise p.Error('reload failed')
        self.run.side_effect = run
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual(json.loads((self.state / 'state.json').read_bytes())['phase'], 'rollback_pending')
        self.run.side_effect = None; self.verify.side_effect = None
        self.publish()
        self.assertEqual(json.loads((self.state / 'state.json').read_bytes())['phase'], 'complete')

    def test_manual_change_or_fixed_file_conflict_is_not_overwritten(self):
        (self.dest / 'common.py').write_bytes(b'conflicting release')
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual((self.dest / 'common.py').read_bytes(), b'conflicting release')
        self.assertEqual(self.web.read_bytes(), self.original)
        (self.dest / 'common.py').unlink(); self.publish()
        self.web.write_bytes(b'manual nginx change')
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual(self.web.read_bytes(), b'manual nginx change')

    def test_symlink_and_unknown_existing_route_are_rejected(self):
        (self.dest / 'common.py').symlink_to(self.web)
        with self.assertRaises(p.Error): self.publish()
        self.assertEqual(self.web.read_bytes(), self.original)
        with self.assertRaises(p.Error): p.augment(self.original + p.PREFIX.encode(), self.endpoint)

    def test_existing_exact_route_without_journal_is_read_only(self):
        for name, data in self.values.items(): (self.dest / name).write_bytes(data)
        self.web.write_bytes(p.augment(self.original, self.endpoint))
        self.publish(); self.run.assert_not_called()
        self.assertFalse((self.state / 'state.json').exists())


class VerifyTests(unittest.TestCase):
    def setUp(self):
        self.values = {name: ('fixed-' + name).encode() for name in p.NAMES}
        self.requests = []
        self.destinations = []
        self.endpoint = urlsplit('https://hub-b.example.test:9444')
        self.overrides = {}
        self.clock = 0.0
        test = self

        class Response:
            def __init__(self, method, path):
                self.method, self.path = method, path
                fallback = 200
                if path == '/': fallback = 303
                elif path in ('/api/auth/session', p.PREFIX + 'state.json'): fallback = 401
                elif method == 'POST': fallback = 403
                override = test.overrides.get((method, path), [])
                self.status = override.pop(0) if len(override) > 1 else override[0] if override else fallback

            def read(self, size):
                if self.method == 'HEAD' or self.status != 200 or self.path == '/login': return b''
                return test.values.get(self.path.removeprefix(p.PREFIX), b'{}')[:size]

            def getheader(self, name):
                if name == 'Location' and self.path == '/': return '/login?next=%2F'
                if name == 'Content-Length' and self.path.startswith(p.PREFIX):
                    return str(len(test.values.get(self.path.removeprefix(p.PREFIX), b'')))
                return None

        class Connection:
            def __init__(self, host, port, **_kwargs):
                test.destinations.append((host, port))
            def request(self, method, path):
                self.method, self.path = method, path
                test.requests.append((method, path))
            def getresponse(self): return Response(self.method, self.path)
            def close(self): pass

        def sleep(seconds): self.clock += seconds
        self.addCleanup(patch.stopall)
        patch.object(p.http.client, 'HTTPSConnection', Connection).start()
        patch.object(p.ssl, 'create_default_context').start()
        patch.object(p.time, 'sleep', side_effect=sleep).start()
        patch.object(p.time, 'monotonic', side_effect=lambda: self.clock).start()

    def test_first_file_waits_for_reloaded_worker_then_checks_every_boundary(self):
        first = ('GET', p.PREFIX + 'upgrade.sh')
        self.overrides[first] = [401, 200]
        p.verify(self.values, self.endpoint)
        self.assertEqual(self.requests.count(first), 2)
        self.assertEqual(set(self.destinations), {('hub-b.example.test', 9444)})
        self.assertEqual(len(self.requests), len(p.NAMES) * 2 + 6)
        self.assertEqual(self.requests[-1], ('POST', p.PREFIX + 'upgrade.sh'))

    def test_first_file_still_unauthorized_after_deadline_is_failure(self):
        first = ('GET', p.PREFIX + 'upgrade.sh')
        self.overrides[first] = [401]
        with self.assertRaisesRegex(p.Error, 'GET .*upgrade.sh.*HTTP 401'):
            p.verify(self.values, self.endpoint)
        self.assertGreaterEqual(self.clock, 10)
        self.assertGreater(len(self.requests), 1)
        self.assertTrue(all(request == first for request in self.requests))

    def test_later_authentication_error_is_not_retried_until_it_looks_safe(self):
        session = ('GET', '/api/auth/session')
        self.overrides[session] = [200, 401]
        with self.assertRaisesRegex(p.Error, 'GET /api/auth/session.*HTTP 200'):
            p.verify(self.values, self.endpoint)
        self.assertEqual(self.requests.count(session), 1)
        self.assertEqual(self.requests[-1], session)


if __name__ == '__main__': unittest.main()
