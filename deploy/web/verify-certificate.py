#!/usr/bin/env python3
"""Check the served identity/chain, remaining lifetime and successful reload."""
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import socket
import ssl
import sys
import time


def verify_one(name, certificate_file, port):
    context = ssl.create_default_context()
    with socket.create_connection(("127.0.0.1", port), timeout=5) as connection:
        with context.wrap_socket(connection, server_hostname=name) as tls:
            served = tls.getpeercert(binary_form=True)
            expires = ssl.cert_time_to_seconds(tls.getpeercert()["notAfter"])
    disk = ssl.PEM_cert_to_DER_cert(Path(certificate_file).read_text())
    if hashlib.sha256(served).digest() != hashlib.sha256(disk).digest():
        raise ValueError("served certificate differs from disk")
    if expires - time.time() < 48 * 3600:
        raise ValueError("served certificate has less than 48 hours remaining")


def verify():
    web = Path('/etc/tinyprobe-web')
    endpoints_path = web / 'certificate-endpoints.json'
    if endpoints_path.exists():
        endpoints = json.loads(endpoints_path.read_text())
    else:
        # Legacy IP installs recorded the address in nginx instead of JSON.
        nginx = (web / 'nginx.conf').read_text()
        names = re.findall(r'(?m)^[ \t]*server_name[ \t]+([0-9.]+);[ \t]*$', nginx)
        if len(names) != 1:
            raise ValueError('expected one legacy IP server_name')
        endpoints = [{'name': str(ipaddress.IPv4Address(names[0])),
                      'cert_file': str(web / 'acme/live/tinyprobe-dashboard/cert.pem')}]
    if not isinstance(endpoints,list) or not 1<=len(endpoints)<=2:raise ValueError('invalid certificate endpoints')
    for endpoint in endpoints:
        verify_one(endpoint['name'], endpoint['cert_file'], endpoint.get('port', 8443))


def main():
    for attempt in range(5):
        try:
            verify()
            print("tinyprobe_web_certificate_ok")
            return 0
        except (OSError, ValueError):
            if attempt != 4:
                time.sleep(1)
    print("tinyprobe_web_certificate_check_failed", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
