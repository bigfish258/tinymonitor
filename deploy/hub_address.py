"""Agent 打包工具只从 Hub 配置提取公开入口。"""
import json
from pathlib import Path
import re
from urllib.parse import urlsplit


DEFAULT_CONFIG = Path('/etc/tinyprobe-hub/hub.json')


def validate_origin(value):
    message = 'Hub 公开地址需要是 HTTPS 域名或地址，可带端口，不可带路径、账号或查询参数。'
    if not isinstance(value, str) or not re.fullmatch(r'https://(?:[A-Za-z0-9.-]+|\[[a-fA-F0-9:.]+\])(?::[0-9]+)?', value):
        raise ValueError(message)
    try:
        parsed = urlsplit(value)
        if not parsed.hostname or parsed.port == 0:
            raise ValueError(message)
    except ValueError:
        raise ValueError(message) from None
    return value


def read_public_url(path):
    try:
        with Path(path).open(encoding='utf-8') as source:
            value = json.load(source)['enrollment']['public_url']
    except (OSError, UnicodeError, ValueError, TypeError, KeyError):
        raise ValueError('无法从 Hub 配置读取 enrollment.public_url。') from None
    return validate_origin(value)


def add_origin_arguments(parser):
    group = parser.add_mutually_exclusive_group()
    group.add_argument('--hub-config', type=Path, default=DEFAULT_CONFIG, help='Hub 配置文件，默认 %(default)s')
    group.add_argument('--public-url', help='离线构建时显式指定的 HTTPS 入口')


def resolve_origin(args):
    try:
        if args.public_url is not None:
            return validate_origin(args.public_url)
        return read_public_url(args.hub_config)
    except ValueError as error:
        raise SystemExit(str(error)) from None
