#!/usr/bin/env python3
"""Build fixed Hub installation and update packages for GitHub."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import downloads

ROOT=Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'deploy'))
from hub_address import validate_origin

INSTALL_ARCHIVE = 'tinyprobe-hub.tar.gz'
UPDATE_ARCHIVE = 'tinymonitor-hub-update.tar.gz'
HUB_PROGRAMS = ('hub-linux-amd64', 'hub-linux-arm64')
RELEASE_NOTICES = ('LICENSE', 'THIRD_PARTY_NOTICES')

SOURCES={
    'LICENSE':'LICENSE',
    'install.py':'deploy/hub/install.py',
    'downloads.py':'deploy/hub/downloads.py',
    'agent-rejoin.py':'deploy/enroll/rejoin.py',
    'agent-rejoin.sh.in':'deploy/enroll/rejoin.sh.in',
    'hub-install.sh.in':'deploy/hub/install.sh.in',
    'agent-install.py':'deploy/enroll/install.py',
    'agent-install.sh.in':'deploy/enroll/install.sh.in',
    'tinyprobe-agent.service':'deploy/systemd/tinyprobe-agent.service',
    'tinyprobe-hub.service':'deploy/systemd/tinyprobe-hub.service',
    'tinyprobe-web.service':'deploy/web/tinyprobe-web.service',
    'tinyprobe-web-renew.service':'deploy/web/tinyprobe-web-renew.service',
    'tinyprobe-web-renew.timer':'deploy/web/tinyprobe-web-renew.timer',
    'sync-domain-certificate.py':'deploy/web/sync-domain-certificate.py',
    'verify-certificate.py':'deploy/web/verify-certificate.py',
    'reload-certificate.sh':'deploy/web/reload-certificate.sh',
}

def build_bundle(out):
    for name,path in SOURCES.items():shutil.copyfile(ROOT/path,out/name)
    (out/'THIRD_PARTY_NOTICES').write_bytes(
        (ROOT/'THIRD_PARTY_NOTICES').read_bytes()
        + b'\ntinymonitor project license (MIT)\n\n' + (ROOT/'LICENSE').read_bytes()
    )
    for arch in ['amd64','arm64']:
        env=dict(os.environ,CGO_ENABLED='0',GOOS='linux',GOARCH=arch)
        for role, ldflags in [('hub', '-s -w'), ('agent', '-s -w -X=main.agentVersion=self-service-v2')]:
            subprocess.run(['go','build','-trimpath','-buildvcs=false',f'-ldflags={ldflags}','-o',str(out/(role+'-linux-'+arch)),'./cmd/tinyprobe-'+role],cwd=ROOT,env=env,check=True)
    with tempfile.TemporaryDirectory() as temp:
        generated=Path(temp)/'nginx'
        subprocess.run([sys.executable,str(ROOT/'deploy/enroll/render-nginx.py'),'--output',str(generated),
                        '--domain','fresh.example.invalid','--domain-only','--web-login'],check=True)
        for name in ['nginx.conf','enrollment-proxy.conf','browser-proxy.conf']:
            shutil.copyfile(generated/name,out/name)
    files={p.name:{'size':p.stat().st_size,'sha256':hashlib.sha256(p.read_bytes()).hexdigest()} for p in sorted(out.iterdir())}
    raw=(json.dumps({'version':'hub-v2','files':files},indent=2)+'\n').encode();(out/'manifest.json').write_bytes(raw)
    return raw,files


def write_archive(destination, source, prefix=''):
    with tarfile.open(destination, 'x:gz', format=tarfile.USTAR_FORMAT) as archive:
        if prefix:
            directory = tarfile.TarInfo(prefix.rstrip('/'))
            directory.type = tarfile.DIRTYPE
            directory.mode = 0o755
            archive.addfile(directory)
        for path in sorted(source.iterdir()):
            name = path.name if path.name in RELEASE_NOTICES else prefix + path.name
            info = tarfile.TarInfo(name)
            info.mode = 0o755 if prefix and path.name in HUB_PROGRAMS else 0o644
            info.size = path.stat().st_size
            with path.open('rb') as data:
                archive.addfile(info, data)


def checksum(path):
    with path.open('rb') as data:
        return hashlib.file_digest(data, 'sha256').hexdigest()


def github_entrypoints(out, repo, tag):
    base = f'https://github.com/{repo}/releases/download/{tag}'
    entries = {'install.sh': INSTALL_ARCHIVE, 'update-hub.sh': UPDATE_ARCHIVE}
    sums = []
    for entry, asset in entries.items():
        digest = checksum(out / asset)
        template = (ROOT / f'deploy/hub/github-{entry}.in').read_text()
        script = template.replace('@@ASSET_URL@@', f'{base}/{asset}').replace('@@SHA256@@', digest)
        (out / entry).write_text(script)
        sums.append(f'{checksum(out / entry)}  {entry}\n')
        sums.append(f'{digest}  {asset}\n')
    (out / 'SHA256SUMS').write_text(''.join(sums))


def github_assets(out, repo, tag):
    with tempfile.TemporaryDirectory(prefix='tinyprobe-hub-bundle-') as stage:
        bundle = Path(stage) / 'install'
        bundle.mkdir()
        build_bundle(bundle)
        write_archive(out / INSTALL_ARCHIVE, bundle)

        update = Path(stage) / 'hub-update'
        update.mkdir()
        for name in (*HUB_PROGRAMS, *RELEASE_NOTICES):
            shutil.copyfile(bundle / name, update / name)
        shutil.copyfile(ROOT / 'deploy/hub/update-hub.sh', update / 'update-hub.sh')
        (update / 'SHA256SUMS').write_text(''.join(f'{checksum(update / name)}  {name}\n' for name in HUB_PROGRAMS))
        write_archive(out / UPDATE_ARCHIVE, update, prefix='hub-update/')
    github_entrypoints(out, repo, tag)
    print(f'已生成 {repo} {tag} 的首装、Hub 更新入口与 SHA256SUMS。')


def main():
    parser=argparse.ArgumentParser()
    source=parser.add_mutually_exclusive_group(required=True)
    source.add_argument('--public-url', help='自有 Hub 下载站的 HTTPS 地址')
    source.add_argument('--github-repo', help='GitHub 仓库的 OWNER/REPO')
    parser.add_argument('--tag', help='GitHub Release 标签')
    parser.add_argument('--output', required=True)
    args=parser.parse_args()
    if args.github_repo is not None:
        if (not re.fullmatch(r'[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*/[A-Za-z0-9_.-]+', args.github_repo)
                or args.github_repo.split('/')[1] in ('.','..')
                or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]*', args.tag or '')):
            parser.error('需要有效的 --github-repo OWNER/REPO 和 --tag vX.Y.Z。')
    else:
        if args.tag is not None:
            parser.error('--tag 仅用于 GitHub Release。')
        try:
            validate_origin(args.public_url)
        except ValueError as error:
            parser.error(str(error))
    out=Path(args.output).resolve()
    try:
        out.mkdir(parents=True, exist_ok=False)
    except FileExistsError:
        raise SystemExit('固定发行目录已存在，拒绝覆盖。') from None
    if args.github_repo:
        github_assets(out, args.github_repo, args.tag)
        return
    raw,files=build_bundle(out)
    for name,update in [('install.sh',False),('update-downloads.sh',True)]:
        (out/name).write_text(downloads.bootstrap((out/'hub-install.sh.in').read_text(),args.public_url,raw,files,update))
    print('Built public fresh-Hub release; no credentials. Same-source hashes are not independent signatures.')

if __name__=='__main__':main()
