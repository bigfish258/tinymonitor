#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf '%s\n' "$1" >&2; exit 1; }
[[ $EUID == 0 ]] || fail '用 sudo 或 root 运行这条命令。'
bundle=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
case $(uname -m) in
    x86_64) artifact=hub-linux-amd64 ;;
    aarch64) artifact=hub-linux-arm64 ;;
    *) fail '此更新包只支持 Linux amd64 和 arm64。' ;;
esac
[[ $(uname -s) == Linux ]] || fail '请在安装 Hub 的 Linux VPS 上执行。'

hub=/usr/local/bin/tinyprobe-hub
config=/etc/tinyprobe-hub/hub.json
unit=tinyprobe-hub.service
exec 9</var/lib
flock -n 9 || fail '正在进行另一次安装、卸载或更新。'
[[ -f $hub && ! -L $hub && $(stat -c '%u:%h' "$hub") == 0:1 ]] || fail '未找到标准位置的 Hub 程序。'
[[ -f $config && $(systemctl show "$unit" --value -p ExecStart) == *"$hub serve --config $config"* ]] ||
    fail '此命令只适用于使用标准首装配置的 Hub。'
systemctl is-active --quiet "$unit" || fail 'Hub 当前未启动。先核对服务状态。'

login_page() { curl --noproxy '*' -fsS --max-time 2 http://127.0.0.1:4312/login 2>/dev/null; }
wait_for_login() {
    local marker=$1 body
    for ((attempt=0; attempt<25; attempt++)); do
        if body=$(login_page) && [[ $body == *"$marker"* ]] && systemctl is-active --quiet "$unit"; then
            return 0
        fi
        sleep 1
    done
    return 1
}
current_page=$(login_page) || fail '本机网页登录入口未就绪。'
[[ $current_page == *'id="login-form"'* ]] || fail '此命令需要现有 Hub 的网页登录功能。'

stop_hub() {
    systemctl stop "$unit" || return 1
    case $(systemctl show "$unit" --value -p ActiveState) in
        inactive|failed) return 0 ;;
        *) return 1 ;;
    esac
}

restore_database() {
    local suffix path
    [[ $(realpath -e -- "$db_dir") == "$db_dir" ]] || return 1
    for suffix in '' -wal -shm -journal; do
        path=$database$suffix
        if [[ -e $path || -L $path ]]; then
            [[ -f $path && ! -L $path && $(stat -c '%h' -- "$path") == 1 ]] || return 1
        fi
    done
    failed_db=$(mktemp -d -- "$db_dir/.tinymonitor-failed-db.XXXXXXXX") || return 1
    install -o "$db_uid" -g "$db_gid" -m "$db_mode" -- \
        "$backup/history.sqlite" "$failed_db/restored.sqlite" || return 1
    sync -f "$failed_db/restored.sqlite" || return 1
    # Keep the failed database and its sidecars together, away from the restored file.
    for suffix in '' -wal -shm -journal; do
        path=$database$suffix
        if [[ -e $path ]]; then
            mv -T -- "$path" "$failed_db/failed.sqlite$suffix" || return 1
        fi
    done
    mv -T -- "$failed_db/restored.sqlite" "$database" && sync -f "$db_dir"
}

restore_hub() {
    stop_hub || return 1
    if [[ $rollback == restore ]]; then
        cat -- "$backup/hub.old" > "$hub" && cmp -s "$backup/hub.old" "$hub" &&
            sync -f "$hub" && restore_database || return 1
    fi
    systemctl reset-failed "$unit" 2>/dev/null || :
    systemctl start "$unit" && wait_for_login 'id="login-form"'
}

scratch=$(mktemp -d /var/tmp/tinymonitor-update.XXXXXXXX)
backup=''
failed_db=''
rollback=no
finish() {
    local rc=$1
    trap - EXIT
    trap '' HUP INT TERM
    if [[ $rollback != no ]]; then
        if restore_hub; then
            printf '更新失败，旧版 Hub 已恢复。备份在 %s\n' "$backup" >&2
            if [[ -n $failed_db ]]; then
                printf '新版数据库文件保存在 %s\n' "$failed_db" >&2
            fi
        else
            printf '自动回退未完成。请核对服务状态。原程序和数据库备份在 %s\n' "$backup" >&2
            if [[ -n $failed_db ]]; then
                printf '回退现场在 %s\n' "$failed_db" >&2
            fi
        fi
    fi
    rm -f -- "$scratch/$artifact" "$scratch/SHA256SUMS"
    rmdir -- "$scratch"
    exit "$rc"
}
trap 'finish "$?"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

cp -- "$bundle/$artifact" "$scratch/$artifact"
awk -v name="$artifact" '
    NF == 2 && $2 == name && length($1) == 64 && $1 ~ /^[0-9a-f]+$/ { print; found++ }
    END { if (found != 1) exit 1 }
' "$bundle/SHA256SUMS" > "$scratch/SHA256SUMS"
(cd -- "$scratch" && sha256sum -c SHA256SUMS)
if [[ $current_page == *'data-theme='* ]] && cmp -s "$scratch/$artifact" "$hub"; then
    printf '%s\n' 'Hub 已是此候选版本。'
    exit 0
fi
chmod 0755 "$scratch"
chmod 0555 "$scratch/$artifact"
runuser -u tinyprobe-hub -- "$scratch/$artifact" validate --config "$config" >/dev/null
database=$(python3 -I -c '
import json, os, sys
with open(sys.argv[1], encoding="utf-8") as config:
    paths = [value for key, value in json.load(config, object_pairs_hook=list)
             if key.casefold() == "database_path"]
if len(paths) != 1 or not isinstance(paths[0], str):
    sys.exit(1)
path = paths[0]
if not os.path.isabs(path) or any(c in path for c in "\0\r\n"):
    sys.exit(1)
print(path)
' "$config") || fail '无法读取 Hub 的数据库路径。'
[[ -f $database && $(realpath -e -- "$database") == "$database" && $(stat -c '%h' -- "$database") == 1 ]] ||
    fail '数据库必须是配置路径的常规文件，且没有链接。'
db_dir=$(dirname -- "$database")
read -r db_uid db_gid db_mode <<< "$(stat -c '%u %g %a' -- "$database")"
printf '%s\n' '候选程序校验通过，正在备份 Hub。'
backup=$(mktemp -d /var/backups/tinymonitor-hub.XXXXXXXX)
cp -- "$hub" "$backup/hub.old"
"$hub" backup --config "$config" --output "$backup/history.sqlite"
sync -f "$backup"
printf '备份已写入 %s\n' "$backup"

rollback=restart
stop_hub
rollback=restore
cat -- "$scratch/$artifact" > "$hub"
cmp -s "$scratch/$artifact" "$hub"
sync -f "$hub"
systemctl start "$unit"
wait_for_login 'data-theme=' || fail '新版 Hub 登录页未在期限内就绪。'
rollback=no
printf '%s\n' 'Hub 已更新。打开原面板地址重新登录，然后进入「外观」。'
