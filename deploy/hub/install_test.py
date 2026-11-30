import hashlib
import importlib.util
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).parent))
spec=importlib.util.spec_from_file_location('hub_installer',Path(__file__).with_name('install.py'))
m=importlib.util.module_from_spec(spec);spec.loader.exec_module(m)

class HubInstallTests(unittest.TestCase):
    def test_domain_rejects_configuration_injection(self):
        for value in ['127.0.0.1','https://example.com','example.com:8443','a;root.com','a\nlocation.com','a..com','-a.com','a-.com','a'*64+'.com','localhost']:
            with self.subTest(value=value),self.assertRaises(m.InstallError):m.domain_name(value)
        self.assertEqual(m.domain_name('Probe.Example.COM'),'probe.example.com')

    def test_fresh_config_has_no_static_identity_and_separate_root(self):
        config=m.make_config('probe.example.com')
        self.assertEqual(config['agents'],[]);self.assertFalse(config['telegram']['enabled'])
        self.assertEqual(config['dashboard_listen'],'127.0.0.1:4312')
        self.assertEqual(config['enrollment']['v2']['hub_url'],'https://probe.example.com:9443')
        self.assertNotIn('/etc/tinyprobe/',json.dumps(config))

    def test_ip_install_config_uses_default_tls_and_web_login(self):
        ip = m.public_host(' 8.8.8.8 ')
        self.assertEqual(ip, '8.8.8.8')
        config = m.make_config(ip)
        self.assertNotIn('domain_tls', config)
        self.assertEqual(config['enrollment']['public_url'], 'https://8.8.8.8:8443')
        self.assertEqual(config['enrollment']['v2']['hub_url'], 'https://8.8.8.8:9443')
        self.assertEqual(config['web_login']['password_file'], '/etc/tinyprobe-hub/dashboard.htpasswd')
        for value in ('127.0.0.1', '10.1.2.3', '100.64.0.1', '224.1.2.3', '192.0.2.2', '8.8.8.8:8443', '8.8.8.500', '::1'):
            with self.subTest(value=value), self.assertRaises(m.InstallError):
                m.public_host(value)

    def test_ip_validation_uses_local_interface_without_dns(self):
        addresses = [{'addr_info': [{'family':'inet', 'local':'8.8.8.8'}]}]
        with patch.object(m.socket, 'getaddrinfo') as dns, \
                patch.object(m.subprocess, 'check_output', return_value=json.dumps(addresses).encode()), \
                patch.object(m.http.client, 'HTTPConnection') as metadata:
            m.check_ipv4('8.8.8.8')
            dns.assert_not_called()
            metadata.assert_not_called()

    def test_public_ports_match_listeners_and_enrollment(self):
        for web, ingest, authority in [(18443, 19443, 'hub.example:18443'), (443, 9443, 'hub.example')]:
            with self.subTest(web=web, ingest=ingest):
                config = m.make_config('hub.example', web, ingest)
                enrollment = config['enrollment']
                self.assertEqual(config['ingest_listen'], f'0.0.0.0:{ingest}')
                self.assertEqual(config['dashboard_listen'], '127.0.0.1:4312')
                self.assertEqual(enrollment['public_url'], 'https://' + authority)
                for version in (enrollment, enrollment['v2']):
                    self.assertEqual(version['hub_url'], f'https://hub.example:{ingest}')

    def test_preflight_binds_only_selected_and_reserved_ports(self):
        with patch.object(m.Path, 'read_text', return_value='1024'), patch.object(m.socket.socket, 'bind') as bind:
            m.check_ports(18443, 19443)
            self.assertEqual([c.args[0][1] for c in bind.call_args_list], [80, 18443, 19443, 4312])
            bind.reset_mock()
            for web, ingest in ((18443, 18443), (80, 19443), (18443, 4312), (0, 9443), (8443, 65536), (443, 9443)):
                with self.subTest(web=web, ingest=ingest), self.assertRaises(m.InstallError):
                    m.check_ports(web, ingest)
            bind.assert_not_called()

    def test_ip_validation_allows_only_the_gce_assigned_address_behind_nat(self):
        addresses = [{'addr_info': [{'family': 'inet', 'local': '10.128.0.4'}]}]
        with patch.object(m.subprocess, 'check_output', return_value=json.dumps(addresses).encode()), \
                patch.object(m.http.client, 'HTTPConnection') as metadata:
            reply = metadata.return_value.getresponse.return_value.__enter__.return_value
            reply.status = 200
            reply.getheader.return_value = 'Google'
            reply.read.return_value = b'8.8.8.8\n'
            m.check_ipv4('8.8.8.8')
            metadata.return_value.request.assert_called_once_with(
                'GET', '/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip',
                headers={'Metadata-Flavor': 'Google'})
            with self.assertRaises(m.InstallError):
                m.check_ipv4('1.1.1.1')
            reply.getheader.return_value = None
            with self.assertRaises(m.InstallError):
                m.check_ipv4('8.8.8.8')
            metadata.return_value.getresponse.side_effect = TimeoutError
            with self.assertRaises(m.InstallError):
                m.check_ipv4('8.8.8.8')

    def test_auto_public_host_prefers_single_global_interface(self):
        with patch.object(m,'local_ipv4_addresses',return_value={m.ipaddress.IPv4Address('8.8.8.8')}), \
                patch.object(m,'gce_external_ipv4') as metadata:
            self.assertEqual(m.auto_public_host(),'8.8.8.8')
            metadata.assert_not_called()

    def test_auto_public_host_uses_gce_external_address_for_nat(self):
        with patch.object(m,'local_ipv4_addresses',return_value={m.ipaddress.IPv4Address('10.128.0.4')}), \
                patch.object(m,'gce_external_ipv4',return_value=m.ipaddress.IPv4Address('8.8.8.8')):
            self.assertEqual(m.auto_public_host(),'8.8.8.8')

    def test_auto_public_host_rejects_ambiguous_or_missing_addresses(self):
        for addresses in [set(), {m.ipaddress.IPv4Address('8.8.8.8'),m.ipaddress.IPv4Address('1.1.1.1')}]:
            with self.subTest(addresses=addresses),patch.object(m,'local_ipv4_addresses',return_value=addresses),patch.object(m,'gce_external_ipv4',return_value=None),self.assertRaises(m.InstallError):
                m.auto_public_host()

    def test_dry_run_does_not_prompt_or_mutate(self):
        original=sys.argv
        sys.argv=['install.py','--bundle-dir','/tmp/fixture','--address','probe.example.com','--dry-run']
        try:
            with patch.object(m,'verify_bundle'),patch.object(m,'preflight',return_value='amd64'), \
                    patch.object(m,'resolve_public_host',return_value='probe.example.com'),patch.object(m,'check_dns'), \
                    patch.object(m,'missing_packages',return_value=({},set())),patch.object(m,'dependencies') as dependencies, \
                    patch.object(m,'configure') as configure,patch.object(m,'acceptance') as acceptance, \
                    patch.object(m,'prepare_certificate') as certificate,patch.object(m,'directory') as directory, \
                    patch('builtins.input',side_effect=AssertionError('dry-run prompted')):
                with tempfile.NamedTemporaryFile() as lock,patch.object(m.os,'open',return_value=lock.fileno()),patch.object(m.os,'close'),patch.object(m.fcntl,'flock'):
                    m.main()
            dependencies.assert_not_called();configure.assert_not_called();acceptance.assert_not_called();certificate.assert_not_called();directory.assert_not_called()
        finally:sys.argv=original

    def test_github_wrapper_forwards_cli_options(self):
        template=(Path(__file__).with_name('github-install.sh.in')).read_text()
        self.assertIn('"$work/bundle/install.py" --bundle-dir "$work/bundle" "$@"',template)

    def test_github_dry_run_without_python_stops_before_setup(self):
        template = Path(__file__).with_name('github-install.sh.in').resolve()
        shell = """
command() { [[ "$*" != '-v python3' ]] && builtin command "$@"; }
mktemp() { echo 'unexpected mktemp' >&2; return 90; }
function /usr/bin/apt-get { echo 'unexpected apt-get' >&2; return 91; }
source "$@"
"""
        for args in [('--dry-run',), ('--address', 'auto', '--dry-run')]:
            with self.subTest(args=args):
                run = subprocess.run(['bash', '-c', shell, 'test', str(template), *args],
                                     capture_output=True, text=True, timeout=5)
                self.assertEqual(run.returncode, 1, run.stderr)
                self.assertEqual(run.stdout, '')
                self.assertRegex(run.stderr, r'\A缺少 python3[^\n]*\n\Z')

    def test_accept_acme_terms_flag_skips_second_confirmation(self):
        original=sys.argv
        sys.argv=['install.py','--bundle-dir','/tmp/fixture','--address','8.8.8.8','--accept-acme-terms']
        prompts=[]
        try:
            with tempfile.TemporaryDirectory() as temp, \
                    patch.object(m,'verify_bundle'),patch.object(m,'preflight',return_value='amd64'), \
                    patch.object(m,'resolve_public_host',return_value='8.8.8.8'),patch.object(m,'check_ipv4'), \
                    patch.object(m,'check_ports'),patch.object(m,'dependencies'),patch.object(m,'prepare_certificate'), \
                    patch.multiple(m,configure=unittest.mock.DEFAULT,acceptance=unittest.mock.DEFAULT, \
                                   uninstall_ownership=unittest.mock.DEFAULT) as application, \
                    patch.object(m,'directory'),patch.object(m,'save_state'),patch.object(m,'safe_parents'), \
                    patch.object(m,'CERTBOT_VENV',Path(temp)/'certbot'),patch.object(m.getpass,'getpass',side_effect=['a'*16,'a'*16]), \
                    patch('builtins.input',side_effect=lambda prompt: prompts.append(prompt) or 'yes'):
                application['configure'].return_value='https://8.8.8.8:8443'
                application['uninstall_ownership'].return_value={}
                with tempfile.NamedTemporaryFile() as lock,patch.object(m.os,'open',return_value=lock.fileno()),patch.object(m.os,'close'),patch.object(m.fcntl,'flock'):
                    m.main()
            self.assertEqual(prompts,['地址和入站端口已准备好？输入 yes：'])
        finally:sys.argv=original

    def test_certbot_uses_ip_identifier_and_shortlived_profile(self):
        with patch.object(m, 'run') as run:
            m.issue_certificate('8.8.8.8',Path('/tmp/attempt-log'))
            argv = run.call_args.args[0]
            self.assertEqual(argv[0], '/opt/tinyprobe-hub-certbot/bin/certbot')
            self.assertEqual(argv[argv.index('--ip-address')+1], '8.8.8.8')
            self.assertEqual(argv[argv.index('--required-profile')+1], 'shortlived')
            self.assertEqual(argv[argv.index('--logs-dir')+1], '/tmp/attempt-log')
            self.assertNotIn('-d', argv)
            m.issue_certificate('probe.example.com',Path('/tmp/attempt-log'))
            argv = run.call_args.args[0]
            self.assertEqual(argv[0], '/usr/bin/certbot')
            self.assertEqual(argv[argv.index('-d')+1], 'probe.example.com')
            self.assertNotIn('--ip-address', argv)

    def test_certificate_failure_can_retry_original_install(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            web, work, venv = (root / name for name in ('web', 'work', 'venv'))
            agent = root / 'existing-agent'
            agent.write_bytes(b'keep')

            def issue(host, logs):
                self.assertEqual(host, '8.8.8.8')
                (web / 'acme').mkdir(0o700)
                (web / 'acme/account').write_bytes(b'test-account')
                (logs / 'letsencrypt.log').write_bytes(b'test-connection-timeout')

            def fail(host, logs):
                issue(host, logs)
                (venv / 'python-link').symlink_to(agent)
                raise subprocess.CalledProcessError(1, 'certbot')

            with patch.multiple(m, WEB=web, WEB_WORK=work, CERTBOT_VENV=venv), \
                    patch.object(m, 'safe_parents'), patch.object(m, 'prepare_ip_certbot'), \
                    patch.object(m.Path, 'read_text', return_value=''), \
                    patch.object(m.tempfile, 'tempdir', temp), patch.object(m, 'issue_certificate', side_effect=fail):
                with self.assertRaises(subprocess.CalledProcessError):
                    m.prepare_certificate('8.8.8.8')
                self.assertTrue(all(not path.exists() for path in (web, work, venv)))
                failure_logs = list(root.glob('tinyprobe-acme-*'))
                self.assertEqual(len(failure_logs), 1)
                self.assertEqual(failure_logs[0].stat().st_mode & 0o777, 0o700)
                self.assertEqual((failure_logs[0] / 'letsencrypt.log').read_bytes(), b'test-connection-timeout')
                with patch.object(m, 'issue_certificate', side_effect=issue):
                    m.prepare_certificate('8.8.8.8')
                self.assertEqual((web / 'acme/account').read_bytes(), b'test-account')
                self.assertTrue((work / 'acme').is_dir() and venv.is_dir())
                self.assertEqual(sorted(root.glob('tinyprobe-acme-*')), failure_logs)
                self.assertEqual(agent.read_bytes(), b'keep')

    def test_certificate_cleanup_refuses_replaced_or_mounted_directory(self):
        for conflict in ('replacement', 'mount'):
            with self.subTest(conflict=conflict), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                owned = root / 'owned'
                owned.mkdir(0o700)
                fd = os.open(owned, os.O_RDONLY | os.O_DIRECTORY)
                try:
                    if conflict == 'replacement':
                        owned.rename(root / 'original')
                        owned.mkdir(0o700)
                    sentinel = owned / 'sentinel'
                    sentinel.write_bytes(b'keep')
                    mountinfo = f'1 2 0:1 / {owned}/somewhere rw - tmpfs tmpfs rw' if conflict == 'mount' else ''
                    with patch.object(m, 'safe_parents'), patch.object(m.Path, 'read_text', return_value=mountinfo):
                        with self.assertRaisesRegex(m.InstallError, '已保留现场'):
                            m.clear_certificate_preparation({owned: fd})
                    self.assertEqual(sentinel.read_bytes(), b'keep')
                finally:
                    os.close(fd)

    def test_templates_isolate_hub_from_existing_agent(self):
        root=Path(__file__).resolve().parents[2]
        for path in ['deploy/systemd/tinyprobe-hub.service','deploy/web/sync-domain-certificate.py','deploy/web/tinyprobe-web-renew.service']:
            result=m.render((root/path).read_text(),'probe.example.com')
            self.assertNotIn('/etc/tinyprobe/',result);self.assertNotIn('ReadOnlyPaths=/etc/tinyprobe\n',result)
            self.assertIn('/etc/tinyprobe-hub',result)
        renewal=(root/'deploy/web/tinyprobe-web-renew.service').read_text()
        self.assertIn('/opt/tinyprobe-hub-certbot/bin/certbot renew',m.render(renewal,'192.0.2.44'))
        self.assertIn('/usr/bin/certbot renew',m.render(renewal,'probe.example.com'))

    def test_dns_requires_only_local_public_ipv4(self):
        interface=json.dumps([{'addr_info':[{'family':'inet','local':'8.8.8.8'}]}]).encode()
        for values,valid in [(['8.8.8.8'],True),(['1.1.1.1'],False),(['8.8.8.8','2606:4700:4700::1111'],False),(['127.0.0.1'],False)]:
            answers=[(socket.AF_INET,socket.SOCK_STREAM,6,'',(v,0)) for v in values]
            with patch.object(m.socket,'getaddrinfo',return_value=answers),patch.object(m.subprocess,'check_output',return_value=interface):
                if valid:m.check_dns('example.com')
                else:
                    with self.assertRaises(m.InstallError):m.check_dns('example.com')

    def test_bound_port_fails_without_stopping_service(self):
        with patch.object(m.socket.socket,'bind',side_effect=OSError('busy')),patch.object(m.subprocess,'run') as run:
            with self.assertRaises(m.InstallError):m.check_ports()
            run.assert_not_called()

    def test_public_paths_are_exact_whitelist(self):
        result=m.public_locations()
        self.assertEqual(result.count('location = '),len(m.FILES)+7)
        self.assertNotIn('secrets',result);self.assertNotIn('management',result)
        self.assertNotIn('location /',result)

    def test_bundle_tamper_and_extra_members_refused(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp);entries={}
            for name in m.FILES:
                (root/name).write_bytes(b'fixture');entries[name]={'size':7,'sha256':hashlib.sha256(b'fixture').hexdigest()}
            (root/'manifest.json').write_text(json.dumps({'version':'hub-v2','files':entries}));m.verify_bundle(root)
            (root/'install.py').write_bytes(b'changed')
            with self.assertRaises(m.InstallError):m.verify_bundle(root)
            entries['../evil']={'size':0,'sha256':'0'*64};(root/'manifest.json').write_text(json.dumps({'version':'hub-v2','files':entries}))
            with self.assertRaises(m.InstallError):m.verify_bundle(root)

    def test_write_explicit_modes_and_no_overwrite(self):
        with tempfile.TemporaryDirectory() as temp,patch.object(m.os,'fchown'):
            old=os.umask(0o077)
            try:
                path=Path(temp)/'binary';m.write(path,b'fixture',0o755)
                self.assertEqual(path.stat().st_mode&0o777,0o755)
                with self.assertRaises(FileExistsError):m.write(path,b'replaced')
                self.assertEqual(path.read_bytes(),b'fixture')
                link=Path(temp)/'link';link.symlink_to(path)
                with self.assertRaises(FileExistsError):m.write(link,b'replaced')
            finally:os.umask(old)

    def test_hub_reserves_only_its_own_config_not_agent(self):
        self.assertIn('/etc/tinyprobe/hub.json',m.RESERVED)
        self.assertNotIn('/etc/tinyprobe',m.RESERVED)
        for path in ('/etc/tinyprobe/agent.json','/etc/tinyprobe-install','/etc/tinyprobe-upgrade',
                     '/usr/local/bin/tinyprobe-agent','/etc/systemd/system/tinyprobe-agent.service'):
            self.assertNotIn(path, set(map(str,m.RESERVED)))

    def test_failed_install_stops_renewal_before_hub_even_after_timeout(self):
        commands=[]
        def fake(argv,**kwargs):
            commands.append(argv)
            if len(commands)==2:raise subprocess.TimeoutExpired(argv,40)
            return subprocess.CompletedProcess(argv,0)
        with patch.object(m.subprocess,'run',side_effect=fake):m.stop_partial_install()
        self.assertEqual(commands[1][-1],'tinyprobe-web-renew.service')
        self.assertEqual(commands[-1][-1],'tinyprobe-hub')
        self.assertEqual(len(commands),4)

    def test_dependency_command_failure_is_reaped(self):
        process=unittest.mock.Mock(pid=1234567,returncode=-15)
        process.communicate.side_effect=[subprocess.TimeoutExpired('apt',1),(None,None)]
        with patch.object(m.subprocess,'Popen',return_value=process) as start,patch.object(m.os,'killpg') as kill:
            with self.assertRaises(subprocess.TimeoutExpired):m.run(['apt'],timeout=1)
            self.assertTrue(start.call_args.kwargs['start_new_session'])
            kill.assert_called_once();self.assertEqual(process.communicate.call_count,2)

    def test_configuration_materializes_without_touching_existing_agent(self):
        bundle=Path(os.environ.get('HUB_TEST_BUNDLE',str(Path(__file__).resolve().parents[2]/'dist/hub-v2-candidate'))).resolve()
        if not bundle.exists():self.skipTest('build candidate package first')
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp)
            def mapped(value):
                path=Path(value)
                if path.is_absolute() and not path.is_relative_to(root) and not path.is_relative_to(bundle):return root/str(path).lstrip('/')
                return path
            for p in ['etc/tinyprobe','var/lib','var/log','opt','usr/local/bin','etc/systemd/system']: (root/p).mkdir(parents=True,exist_ok=True)
            agent=root/'etc/tinyprobe/agent.json';agent.write_bytes(b'unchanged-agent-fixture');agent.chmod(0o600)
            before=(agent.read_bytes(),agent.stat().st_mode,agent.stat().st_uid,agent.parent.stat().st_mode)
            config=root/'etc/tinyprobe-hub';web=root/'etc/tinyprobe-web';state=root/'var/lib/tinyprobe-hub-install';state.mkdir()
            web.mkdir()
            public=root/'opt/tinyprobe-hub-installer/v2';commands=[]
            def fake_run(argv,**kwargs):
                commands.append(argv)
                if argv[0]=='/usr/bin/htpasswd':return subprocess.CompletedProcess(argv,0,b'dashboard:$2y$10$'+b'a'*53+b'\n',b'')
                if '--prepare-only' in argv:
                    (config/'domain-tls/current').mkdir(parents=True)
                return subprocess.CompletedProcess(argv,0,b'',b'')
            roots=root/'usr/share/ca-certificates/mozilla';roots.mkdir(parents=True)
            for name in ['ISRG_Root_X1','ISRG_Root_X2']:(roots/(name+'.crt')).write_bytes(b'public-test-root')
            with patch.multiple(m,CONFIG=config,WEB=web,WEB_LOGS=root/'var/log/tinyprobe-web-acme',STATE=state,PUBLIC=public,Path=mapped,HUB_BINARY=mapped(m.HUB_BINARY)),patch.object(m.downloads,'REJOIN',root/'opt/tinyprobe-agent-rejoin/v1'),patch.object(m,'run',side_effect=fake_run),patch.object(m.pwd,'getpwnam',return_value=SimpleNamespace(pw_uid=os.getuid(),pw_gid=os.getgid())),patch.object(m.os,'chown'),patch.object(m.os,'fchown'):
                m.configure(bundle,'amd64','192.0.2.44','test-password-only')
            self.assertEqual(before,(agent.read_bytes(),agent.stat().st_mode,agent.stat().st_uid,agent.parent.stat().st_mode))
            self.assertEqual((config/'enrollment-management.key').stat().st_mode&0o777,0o600)
            self.assertEqual((config/'dashboard.htpasswd').stat().st_mode&0o777,0o640)
            self.assertEqual((root/'usr/local/bin/tinyprobe-hub').stat().st_mode&0o777,0o755)
            saved=json.loads((config/'hub.json').read_text())
            self.assertEqual(saved['agents'],[])
            self.assertNotIn('domain_tls',saved)
            self.assertEqual(saved['web_login']['password_file'],str(config/'dashboard.htpasswd'))
            self.assertNotIn('tinyprobe-agent',json.dumps([a for a in commands if a[0]=='systemctl']))
            nginx=(web/'nginx.conf').read_text();self.assertIn('server_name 192.0.2.44;',nginx);self.assertEqual(nginx.count('\n        server_name '),1)
            self.assertIn('proxy_set_header Cookie $http_cookie;', (web/'browser-proxy.conf').read_text())
            self.assertIn("base='https://192.0.2.44:8443'", (root/'opt/tinyprobe-releases/v2/install.sh').read_text())
            release=root/'opt/tinyprobe-releases/v2'
            notice=(bundle/'THIRD_PARTY_NOTICES').read_bytes()
            self.assertEqual((release/'THIRD_PARTY_NOTICES').read_bytes(),notice)
            self.assertEqual(json.loads((release/'manifest.json').read_bytes())['files']['THIRD_PARTY_NOTICES'],
                             {'size':len(notice),'sha256':hashlib.sha256(notice).hexdigest()})
            self.assertNotIn('test-password-only',(config/'hub.json').read_text())

if __name__=='__main__':unittest.main()
