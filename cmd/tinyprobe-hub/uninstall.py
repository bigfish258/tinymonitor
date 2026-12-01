"""Uninstall the Hub owned by the self-service installer."""

import argparse
import base64
import contextlib
import fcntl
import grp
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import pwd
import re
import shutil
import stat
import subprocess
import sys
import tempfile


CONFIG = Path("/etc/tinyprobe-hub")
WEB = Path("/etc/tinyprobe-web")
STATE = Path("/var/lib/tinyprobe-hub-install")
DATA = Path("/var/lib/tinyprobe")
RUN = Path("/run/tinyprobe-web")
BINARY = Path("/usr/local/bin/tinyprobe-hub")
VENV = Path("/opt/tinyprobe-hub-certbot")
SYSTEMD = Path("/etc/systemd/system")
STAMP = Path("/var/lib/systemd/timers/stamp-tinyprobe-web-renew.timer")
RENEW = "tinyprobe-web-renew"
UNITS = (RENEW + ".timer", RENEW + ".service", "tinyprobe-web.service", "tinyprobe-hub.service")
ACCOUNTS = ("tinyprobe-hub", "tinyprobe-web")
ROOTS = (CONFIG, WEB, DATA, Path("/var/lib/tinyprobe-web"), Path("/var/log/tinyprobe-web-acme"),
         Path("/opt/tinyprobe-releases"), Path("/opt/tinyprobe-hub-installer"),
         Path("/opt/tinyprobe-agent-rejoin"), STATE)
DOWNLOAD_STATE = Path("/var/lib/tinyprobe-downloads-update")
UPGRADE_STATE = Path("/var/lib/tinyprobe-upgrade-publish")
UPGRADE_RELEASE = Path("/opt/tinyprobe-agent-upgrade")
OPTIONAL = (DOWNLOAD_STATE, UPGRADE_STATE, UPGRADE_RELEASE)


class Refuse(Exception):
    pass


def exists(path):
    return os.path.lexists(path)


def refuse(path):
    raise Refuse(f"无法确认归属或发现共享资源：{path}。请先检查该路径。")


def check(path, kind, owners=(0,)):
    info = path.lstat()
    if (not kind(info.st_mode) or info.st_uid not in owners
            or (not stat.S_ISLNK(info.st_mode) and info.st_mode & 0o022)
            or (stat.S_ISREG(info.st_mode) and info.st_nlink != 1)):
        refuse(path)
    return info


def safe_parents(path):
    for parent in reversed(path.parents):
        if exists(parent):
            check(parent, stat.S_ISDIR)


def no_mounts(paths):
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        path = Path(re.sub(r"\\([0-7]{3})", lambda m: chr(int(m[1], 8)), line.split()[4]))
        if any(path == root or root in path.parents for root in paths):
            refuse(path)


@contextlib.contextmanager
def lock(path):
    safe_parents(path)
    check(path, stat.S_ISDIR)
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Refuse(f"另一 Hub 安装、更新或证书操作正在进行：{path}") from None
        yield
    finally:
        os.close(fd)


def read_owned(path, limit=1_048_576):
    safe_parents(path)
    info = check(path, stat.S_ISREG)
    if info.st_size > limit:
        refuse(path)
    return path.read_bytes()


def identity(info):
    return [info.st_dev, info.st_ino]


def save_state(path, state):
    # An interruption leaves the preceding journal usable.
    fd, temporary = tempfile.mkstemp(prefix=".uninstall-", dir=path.parent)
    try:
        with os.fdopen(fd, "w") as out:
            json.dump(state, out)
            out.flush()
            os.fsync(out.fileno())
        os.replace(temporary, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        if exists(temporary):
            os.unlink(temporary)


def service_account(name, identifiers, allow_missing):
    uid, gid = identifiers
    if uid <= 0 or gid <= 0:
        refuse(name)
    try:
        user = pwd.getpwnam(name)
    except KeyError:
        user = None
    try:
        group = grp.getgrnam(name)
    except KeyError:
        group = None
    if (not user and not allow_missing
            or user and (user.pw_uid, user.pw_gid, user.pw_dir, user.pw_shell)
            != (uid, gid, "/nonexistent", "/usr/sbin/nologin")
            or user and not group
            or group and (group.gr_gid != gid or set(group.gr_mem) - {name}
                          or any(u.pw_gid == gid and u.pw_name != name for u in pwd.getpwall()))
            or any(u.pw_uid == uid and u.pw_name != name for u in pwd.getpwall())):
        refuse(name)
    return user, group


def command(executable, *args, check_rc=True):
    result = subprocess.run([executable, *args], stdin=subprocess.DEVNULL, capture_output=True,
                            text=True, timeout=100, env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"})
    if check_rc and result.returncode:
        raise Refuse(f"系统命令失败：{Path(executable).name} {' '.join(args)}")
    return result


def systemctl(*args, check_rc=True):
    return command("/usr/bin/systemctl", *args, check_rc=check_rc)


def properties(unit):
    fields = "LoadState,ActiveState,FragmentPath,Names,DropInPaths,ExecStop,ExecStopPost"
    result = systemctl("show", "--no-pager", "--property=" + fields, unit, check_rc=False)
    values = dict(line.split("=", 1) for line in result.stdout.splitlines() if "=" in line)
    if not {"LoadState", "ActiveState"} <= values.keys():
        raise Refuse(f"无法核对 systemd 状态：{unit}")
    return values


def system_files(hashes, resumed):
    files = []
    links = {
        SYSTEMD / "multi-user.target.wants/tinyprobe-hub.service",
        SYSTEMD / "multi-user.target.wants/tinyprobe-web.service",
        SYSTEMD / "timers.target.wants/tinyprobe-web-renew.timer",
    }
    search_paths = command("/usr/bin/systemd-analyze", "unit-paths").stdout.splitlines()
    for unit in UNITS:
        path = SYSTEMD / unit
        for folder in map(Path, search_paths):
            if folder != SYSTEMD and exists(folder / unit):
                refuse(folder / unit)
        props = properties(unit)
        absent = props["LoadState"] == "not-found" and props["ActiveState"] == "inactive"
        if exists(path):
            if hashlib.sha256(read_owned(path)).hexdigest() != hashes[unit]:
                refuse(path)
            files.append(path)
        elif not resumed:
            refuse(path)
        if not absent:
            if (props["LoadState"] != "loaded" or props.get("FragmentPath") != str(path)
                    or props.get("Names") != unit or any(props.get(key) for key in ("ExecStop", "ExecStopPost"))
                    or any(Path(drop).parent.name != "service.d" for drop in props.get("DropInPaths", "").split())):
                refuse(path)
    for tree in (SYSTEMD, Path("/run/systemd/system")):
        if not exists(tree):
            continue
        safe_parents(tree)
        check(tree, stat.S_ISDIR)
        for unit in UNITS:
            if exists(tree / (unit + ".d")):
                refuse(tree / (unit + ".d"))
            if tree != SYSTEMD and exists(tree / unit):
                refuse(tree / unit)
        for directory in tree.iterdir():
            if directory.suffix not in {".wants", ".requires", ".upholds"} or not directory.is_dir():
                continue
            for unit in UNITS:
                link = directory / unit
                if exists(link):
                    safe_parents(link)
                    check(link, stat.S_ISLNK)
                    if link not in links or link.resolve(strict=False) != SYSTEMD / unit:
                        refuse(link)
                    files.append(link)
    safe_parents(STAMP)
    if exists(STAMP):
        check(STAMP, stat.S_ISREG)
        files.append(STAMP)
    return files


def verify_certificate_layout():
    acme = WEB / "acme"
    # The installer writes one certificate lineage into a dedicated Certbot home.
    for label, allowed in (
        ("live", {"tinyprobe-domain", "README"}),
        ("archive", {"tinyprobe-domain"}),
        ("renewal", {"tinyprobe-domain.conf"}),
    ):
        directory = acme / label
        if exists(directory):
            safe_parents(directory)
            check(directory, stat.S_ISDIR)
            for child in directory.iterdir():
                if child.name not in allowed:
                    refuse(child)
    hooks = acme / "renewal-hooks"
    if exists(hooks):
        safe_parents(hooks)
        check(hooks, stat.S_ISDIR)
        for folder in hooks.iterdir():
            if not stat.S_ISDIR(folder.lstat().st_mode) or next(folder.iterdir(), None) is not None:
                refuse(folder)
    renewal = acme / "renewal/tinyprobe-domain.conf"
    if exists(renewal):
        settings = dict(re.findall(r"(?m)^([a-z_]+)\s*=\s*([^\n]+)", read_owned(renewal).decode()))
        for name in ("cert", "privkey", "chain", "fullchain"):
            if settings.get(name) != str(acme / f"live/tinyprobe-domain/{name}.pem"):
                refuse(renewal)
        if settings.get("archive_dir") != str(acme / "archive/tinyprobe-domain"):
            refuse(renewal)


def verify_data_layout():
    config_file = CONFIG / "hub.json"
    if exists(config_file):
        config = json.loads(read_owned(config_file))
        expected = {"database_path": str(DATA / "tinyprobe.db"),
                    "tls_key_file": str(CONFIG / "domain-tls/current/privkey.pem"),
                    "tls_cert_file": str(CONFIG / "domain-tls/current/fullchain.pem")}
        if any(config.get(name) != value for name, value in expected.items()):
            refuse(config_file)
    if exists(DATA):
        for path in DATA.iterdir():
            if path.name == "appearance.json" or re.fullmatch(r"\.appearance-[0-9]+", path.name):
                try:
                    if not stat.S_ISREG(path.lstat().st_mode):
                        refuse(path)
                except FileNotFoundError:
                    pass  # An in-progress save can finish before lstat.
            elif path.name not in {"tinyprobe.db", "tinyprobe.db-wal", "tinyprobe.db-shm", "tinyprobe.db-journal"}:
                refuse(path)


def verify_tree(root, owners):
    def fail(error):
        raise error

    for directory, dirs, files in os.walk(root, followlinks=False, onerror=fail):
        for name in (*dirs, *files):
            path = Path(directory) / name
            try:
                info = check(path, lambda mode: stat.S_ISDIR(mode) or stat.S_ISREG(mode) or stat.S_ISLNK(mode), owners)
            except FileNotFoundError:
                continue  # A running service can remove an ephemeral file during preview.
            if stat.S_ISLNK(info.st_mode):
                dest = Path(os.path.abspath(path.parent / os.readlink(path)))
                same_store = root in dest.parents and root != WEB
                cert_link = (root == WEB and path.parent == WEB / "acme/live/tinyprobe-domain"
                             and dest.parent == WEB / "acme/archive/tinyprobe-domain")
                interpreter = (root == VENV and path.parent == VENV / "bin"
                               and re.fullmatch(r"python3?(?:\.\d+)?", path.name)
                               and re.fullmatch(r"/usr/bin/python3?(?:\.\d+)?", str(dest)))
                if not (same_store or cert_link or interpreter):
                    refuse(path)


def optional_paths(original_nginx, enrolled):
    # The download publisher's journal records the exact before/after Nginx bytes.
    records = []
    if exists(DOWNLOAD_STATE):
        records.append(DOWNLOAD_STATE / "state.json")
    if exists(UPGRADE_STATE):
        safe_parents(UPGRADE_STATE)
        for version in UPGRADE_STATE.iterdir():
            if not re.fullmatch(r"\d{8}(?:-[a-zA-Z0-9._]+)+", version.name):
                refuse(version)
            records.append(version / "state.json")
    proofs = {original_nginx}
    chain = []
    for record in records:
        if enrolled and not exists(record):
            continue
        entry = json.loads(read_owned(record, 4_194_304))
        after = entry["candidate"]
        chain.append((hashlib.sha256(base64.b64decode(entry["before"], validate=True)).hexdigest(),
                      hashlib.sha256(base64.b64decode(after, validate=True)).hexdigest()))
    while chain:
        matches = [pair for pair in chain if pair[0] in proofs]
        if not matches and not enrolled:
            refuse("下载发布记录与本机 Hub 安装记录不符")
        if not matches:
            break
        for pair in matches:
            proofs.add(pair[1])
            chain.remove(pair)
    nginx = WEB / "nginx.conf"
    if exists(nginx) and hashlib.sha256(read_owned(nginx)).hexdigest() not in proofs:
        refuse(nginx)
    current = {}
    for path in OPTIONAL:
        if not exists(path):
            continue
        safe_parents(path)
        info = check(path, stat.S_ISDIR)
        if enrolled and enrolled.get(str(path)) != identity(info):
            refuse(path)
        if path == UPGRADE_RELEASE and not enrolled:
            if not exists(UPGRADE_STATE):
                refuse(path)
            for version in path.iterdir():
                if UPGRADE_STATE / version.name / "state.json" not in records:
                    refuse(version)
        current[str(path)] = identity(info)
    return current


def verify_config_members():
    for base, names in (
        (CONFIG, {"hub.json", "dashboard.htpasswd", "domain-roots.pem", "domain-tls", "enrollment-management.key"}),
        (WEB, {"acme", "nginx.conf", "domain-certificate.json", "certificate-endpoints.json",
               "sync-domain-certificate.py", "verify-certificate.py", "reload-certificate.sh",
               "management-header.conf", "enrollment-proxy.conf", "browser-proxy.conf"}),
        (WEB / "acme", {"accounts", "archive", "live", "renewal", "renewal-hooks", "csr", "keys", ".certbot.lock"}),
    ):
        if exists(base):
            safe_parents(base)
            check(base, stat.S_ISDIR)
            for path in base.iterdir():
                if path.name not in names:
                    refuse(path)


def uninstall(apply):
    if os.geteuid() != 0 or not Path("/run/systemd/system").is_dir():
        raise Refuse("请在 Linux systemd 的 Hub 主机上用 sudo 执行。")
    marker = STATE / "state.json"
    with contextlib.ExitStack() as locks:
        locks.enter_context(lock(Path("/var/lib")))
        no_mounts((STATE,))
        if not exists(marker):
            raise Refuse(f"缺少候选安装器生成的归属记录：{marker}。请核对安装方式。")
        if check(marker, stat.S_ISREG).st_mode & 0o077:
            refuse(marker)
        saved = json.loads(read_owned(marker))
        own = saved.get("ownership") or {}
        stage = saved.get("stage")
        if own.get("version") != 1 or stage not in {"complete", "failed", "uninstalling"}:
            raise Refuse(f"归属记录缺失或不完整：{marker}。请核对安装方式。")
        resumed = stage == "uninstalling"
        roots = list(ROOTS)
        try:
            ipaddress.IPv4Address(saved["domain"])
        except ipaddress.AddressValueError:
            pass
        else:
            roots.append(VENV)
        if (set(own["paths"]) != {str(path) for path in (*roots, BINARY)}
                or set(own["accounts"]) != set(ACCOUNTS) or set(own["units"]) != set(UNITS)):
            refuse(marker)
        no_mounts((*roots, *OPTIONAL, RUN, BINARY, STAMP, *(SYSTEMD / name for name in UNITS)))
        owners = (0, *(ids[0] for ids in own["accounts"].values()))
        accounts = {name: service_account(name, own["accounts"][name], resumed) for name in ACCOUNTS}
        for path in (*roots, BINARY):
            safe_parents(path)
            if exists(path):
                if identity(check(path, stat.S_ISREG if path == BINARY else stat.S_ISDIR, owners)) != own["paths"][str(path)]:
                    refuse(path)
            elif not resumed:
                refuse(path)
        for path in (CONFIG / "domain-tls", DOWNLOAD_STATE):
            if exists(path):
                locks.enter_context(lock(path))
        if exists(UPGRADE_STATE):
            safe_parents(UPGRADE_STATE)
            check(UPGRADE_STATE, stat.S_ISDIR)
            for directory in UPGRADE_STATE.iterdir():
                locks.enter_context(lock(directory))
        verify_config_members()
        verify_certificate_layout()
        verify_data_layout()
        optional = optional_paths(own["nginx"], saved.get("optional") if resumed else None)
        # Remove the state journal last so a repeated command can resume.
        plan = [path for path in (*roots, *map(Path, optional), RUN) if path != STATE and exists(path)]
        for path in (*plan, STATE):
            safe_parents(path)
            check(path, stat.S_ISDIR, owners)
            verify_tree(path, owners)
        files = system_files(own["units"], resumed)
        no_mounts(tuple(files))
        print("将永久删除本机 tinymonitor Hub 的历史、节点注册与认证数据、面板配置、证书私钥及续期任务。", flush=True)
        for path in (*plan, *files, BINARY, STATE):
            if exists(path):
                print("  " + str(path))
        for name, (user, group) in accounts.items():
            if user or group:
                print("  专用用户或组 " + name)
        print("同机 Agent、系统共享证书和软件包由各自的命令管理。", flush=True)
        if not apply:
            print("仅预览。确认清空后运行 sudo /usr/local/bin/tinyprobe-hub uninstall --apply", flush=True)
            return
        if not shutil.rmtree.avoids_symlink_attacks:
            raise Refuse("当前 Python 不支持安全的目录清理。")
        if not resumed:
            saved.update(stage="uninstalling", optional=optional)
            save_state(marker, saved)
        # Stop renewal first. Limit systemd's stop jobs to these exact units.
        for unit in UNITS:
            if properties(unit)["LoadState"] != "not-found":
                systemctl("stop", "--job-mode=ignore-dependencies", unit)
        if any(properties(unit)["ActiveState"] not in {"inactive", "failed"} for unit in UNITS):
            raise Refuse("Hub 服务仍在运行，保留数据。")
        for unit in UNITS:
            if properties(unit)["ActiveState"] == "failed":
                systemctl("reset-failed", unit)
        for path in files:
            if path != STAMP:
                path.unlink(missing_ok=True)
        systemctl("daemon-reload")
        if any(properties(unit)["LoadState"] != "not-found" or properties(unit)["ActiveState"] != "inactive"
               for unit in UNITS):
            raise Refuse("systemd 仍识别 Hub 服务，保留数据。")
        no_mounts((*plan, STATE, BINARY, STAMP))
        if exists(STAMP):
            check(STAMP, stat.S_ISREG)
            STAMP.unlink()
        for path in plan:
            if exists(path):  # systemd may already have removed the runtime directory.
                shutil.rmtree(path)
        for name, (user, _) in accounts.items():
            if user:
                command("/usr/sbin/userdel", name)
            _, group = service_account(name, own["accounts"][name], True)
            if group:
                command("/usr/sbin/groupdel", name)
        BINARY.unlink(missing_ok=True)
        shutil.rmtree(STATE)
        print("tinymonitor Hub 已完全卸载。可以重新运行首装命令。", flush=True)


def main():
    parser = argparse.ArgumentParser(prog="tinyprobe-hub uninstall", allow_abbrev=False)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--dry-run", action="store_true", help="仅预览（默认）")
    mode.add_argument("--apply", action="store_true", help="永久删除本机 Hub 数据")
    args = parser.parse_args()
    try:
        uninstall(args.apply)
    except Refuse as error:
        print(error, file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError, KeyboardInterrupt):
        print("Hub 卸载未完成。请核对安装记录和系统状态，再执行同一条命令继续。", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
