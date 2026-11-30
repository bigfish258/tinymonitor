#!/usr/bin/env python3
"""Publish a validated certificate/key pair through one atomic directory pointer."""
import argparse
import atexit
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import pwd
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import time


OPENSSL = '/usr/bin/openssl'
CA_FILE = Path('/etc/ssl/certs/ca-certificates.crt')


def verify_leaf(source, name):
    certificate = source / 'cert.pem'
    fullchain = source / 'fullchain.pem'
    leaf = certificate.read_text()
    if not fullchain.read_text().lstrip().startswith(leaf.strip()):
        raise ValueError('certificate does not match the served chain')
    try:
        ipaddress.ip_address(name)
    except ValueError:
        identity = '-verify_hostname'
    else:
        identity = '-verify_ip'
    quiet = dict(stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
    subprocess.run([OPENSSL, 'x509', '-in', str(certificate), '-noout',
                    '-checkend', '172800'], **quiet)
    subprocess.run([OPENSSL, 'verify', '-purpose', 'sslserver', identity, name,
                    '-CAfile', str(CA_FILE), '-untrusted', str(fullchain), str(certificate)], **quiet)
    return hashlib.sha256(ssl.PEM_cert_to_DER_cert(leaf)).hexdigest()


def served_fingerprint(name, port):
    with socket.create_connection(('127.0.0.1', port), timeout=5) as raw:
        with ssl.create_default_context().wrap_socket(raw,server_hostname=name) as tls:
            return hashlib.sha256(tls.getpeercert(binary_form=True)).hexdigest()


def switch_pointer(base,target,name='current'):
    temporary=base/(name+'.new-'+secrets.token_hex(8))
    temporary.symlink_to(target)
    os.replace(temporary,base/name)
    fd=os.open(base,os.O_RDONLY|os.O_DIRECTORY)
    try:os.fsync(fd)
    finally:os.close(fd)


def wait_fingerprint(name, port, digest, attempts=20):
    for attempt in range(attempts):
        try:
            if served_fingerprint(name, port)==digest:return
        except (OSError,ValueError):pass
        if attempt+1<attempts:time.sleep(.5)
    raise ValueError('Hub certificate not ready')


def activate_pair(base, name, port, digest, restart):
    # last-good survives interruption after current was switched but before ready.
    good=os.readlink(base/'last-good') if (base/'last-good').is_symlink() else None
    current=os.readlink(base/'current') if (base/'current').is_symlink() else None
    if current!=digest:switch_pointer(base,digest)
    try:
        try:served=served_fingerprint(name, port)
        except (OSError,ValueError):served=None
        if served!=digest:restart()
        wait_fingerprint(name, port, digest)
        switch_pointer(base,digest,'last-good')
    except BaseException:
        if good and good!=digest:
            switch_pointer(base,good);restart();wait_fingerprint(name, port, good)
        raise


def main():
    parser=argparse.ArgumentParser();parser.add_argument('--prepare-only',action='store_true');args=parser.parse_args()
    config=json.loads(Path('/etc/tinyprobe-web/domain-certificate.json').read_text())
    name=config['name'];source=Path('/etc/tinyprobe-web/acme/live/tinyprobe-domain')
    base=Path('/etc/tinyprobe/domain-tls');account=pwd.getpwnam('tinyprobe-hub')
    base.mkdir(mode=0o750,exist_ok=True);os.chown(base,0,account.pw_gid);os.chmod(base,0o750)
    lock=os.open(base,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    atexit.register(os.close,lock)
    fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
    digest=verify_leaf(source,name)
    cert=(source/'fullchain.pem').read_bytes();key=(source/'privkey.pem').read_bytes()
    version=base/digest
    if not version.exists():
        temporary=Path(tempfile.mkdtemp(prefix='.pair-',dir=base));os.chown(temporary,0,account.pw_gid);os.chmod(temporary,0o750)
        for filename,data in [('fullchain.pem',cert),('privkey.pem',key)]:
            with open(temporary/filename,'xb') as output:
                os.fchmod(output.fileno(),0o600);os.fchown(output.fileno(),account.pw_uid,account.pw_gid);output.write(data);output.flush();os.fsync(output.fileno())
        ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER).load_cert_chain(temporary/'fullchain.pem',temporary/'privkey.pem')
        os.rename(temporary,version)
    else:
        if (version/'fullchain.pem').read_bytes()!=cert or (version/'privkey.pem').read_bytes()!=key:raise ValueError('existing certificate pair differs')
    if args.prepare_only:
        if (base/'current').exists():raise ValueError('prepare only is for first installation')
        switch_pointer(base,digest)
        print('tinyprobe_domain_certificate_prepared');return
    activate_pair(base, name, config.get('ingest_port', 9443), digest,
                  lambda: subprocess.run(['systemctl', 'restart', 'tinyprobe-hub'], check=True))
    print('tinyprobe_domain_certificate_synced')


if __name__=='__main__':
    try:main()
    except Exception:
        print('tinyprobe_domain_certificate_sync_failed',file=sys.stderr);sys.exit(1)
