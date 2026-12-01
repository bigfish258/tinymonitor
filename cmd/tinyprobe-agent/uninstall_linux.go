package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"tinyprobe/deploy/systemd"
)

const (
	agentBinary = "/usr/local/bin/tinyprobe-agent"
	agentUnit   = "tinyprobe-agent.service"
	unitDir     = "/etc/systemd/system"
	unitPath    = unitDir + "/" + agentUnit
	bootLink    = unitDir + "/multi-user.target.wants/" + agentUnit
	installDir  = "/etc/tinyprobe-install"

	// The published v0.1.0 unit remains on hosts upgraded in place.
	agentV010UnitSHA256 = "2a10384c445314e209617162e41c4e42bb9a6eb1859e039557d8a0edabc7799a"
)

// All paths are fixed by the installer. Never follow a path from a node config or journal.
func trustedParents(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("目录类型、属主或权限与标准安装不符：%s", dir)
		}
		if dir == "/" {
			return nil
		}
	}
}

func agentSystemctl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("systemctl %s: %w (%s)", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func unitProperties(ctx context.Context) (map[string]string, error) {
	out, err := agentSystemctl(ctx, "show", agentUnit, "--property=LoadState,ActiveState,FragmentPath,DropInPaths,Names,User,ExecStart,ExecStop,ExecStopPost,BoundBy,ConsistsOf,PropagatesStopTo")
	props := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			props[key] = value
		}
	}
	// Some systemd versions return a nonzero status when the named unit no longer exists.
	if props["LoadState"] == "not-found" && props["ActiveState"] == "inactive" {
		return props, nil
	}
	if err != nil {
		return nil, err
	}
	// Distributions and containers can apply service.d defaults to every service.
	// Leave those files alone and reject Agent-specific overrides or custom stop actions.
	for _, path := range strings.Fields(props["DropInPaths"]) {
		if filepath.Base(filepath.Dir(path)) != "service.d" {
			return nil, fmt.Errorf("检测到 Agent 自定义配置 %s，请先核对服务", path)
		}
	}
	if props["LoadState"] != "loaded" || props["FragmentPath"] != unitPath || props["Names"] != agentUnit ||
		props["User"] != "tinyprobe" || !strings.HasPrefix(props["ExecStart"], "{ path="+agentBinary+" ; argv[]="+agentBinary+" run --config "+defaultConfigPath+" ;") ||
		props["ExecStop"] != "" || props["ExecStopPost"] != "" || props["BoundBy"] != "" || props["ConsistsOf"] != "" || props["PropagatesStopTo"] != "" {
		return nil, fmt.Errorf("检测到自定义 Agent 单元、别名或联动停机配置，请先用 systemctl cat %s 核对", agentUnit)
	}
	return props, nil
}

// Use the existing installer lock without creating anything during preview.
func agentInstallLock() (*os.File, error) {
	lock := installDir + "/install.lock"
	if err := trustedParents(lock); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lock, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("无法识别标准 Agent 安装锁：%w", err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		f.Close()
		return nil, errors.New("Agent 安装锁类型、属主或权限不符")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("其他安装、升级或卸载操作正在进行，请稍后重试")
	}
	return f, nil
}

func installedUnit() (bool, error) {
	info, err := os.Lstat(unitPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // A previous uninstall may already have removed the service.
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return false, fmt.Errorf("服务文件类型或权限不符：%s", unitPath)
	}
	data, err := os.ReadFile(unitPath)
	if err == nil && string(data) != systemd.AgentUnit && fmt.Sprintf("%x", sha256.Sum256(data)) != agentV010UnitSHA256 {
		err = fmt.Errorf("服务文件已被修改，请先核对 %s", unitPath)
	}
	return err == nil, err
}

func installedBootLink() (bool, error) {
	link, err := os.Readlink(bootLink)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(filepath.Dir(bootLink), link)
	}
	if filepath.Clean(link) != unitPath {
		return false, fmt.Errorf("开机链接指向自定义单元：%s", bootLink)
	}
	return true, nil
}

func uninstallAgent(ctx context.Context, out io.Writer, apply bool) error {
	if os.Geteuid() != 0 {
		return errors.New("请使用 sudo 预览或卸载本机 Agent")
	}
	lock, err := agentInstallLock()
	if err != nil {
		return err
	}
	defer lock.Close()
	// 地区补点脚本使用配置目录本身作为锁。
	configLock, err := os.OpenFile(agentConfigDir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err == nil {
		defer configLock.Close()
		if err := syscall.Flock(int(configLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return errors.New("Agent 配置正在更新，请稍后重试")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, path := range []string{agentBinary, unitPath, bootLink} {
		if err := trustedParents(path); err != nil {
			return err
		}
	}
	binary, err := os.Lstat(agentBinary)
	hasBinary := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	self, err := os.Stat("/proc/self/exe")
	if err != nil || !self.Mode().IsRegular() || self.Sys().(*syscall.Stat_t).Uid != 0 || self.Mode().Perm()&0022 != 0 ||
		hasBinary && (!os.SameFile(self, binary) || !binary.Mode().IsRegular() || binary.Sys().(*syscall.Stat_t).Nlink != 1) {
		return fmt.Errorf("请从标准安装的程序执行：%s uninstall", agentBinary)
	}
	if !hasBinary {
		exe, err := os.Readlink("/proc/self/exe")
		if err != nil {
			return err
		}
		if err := trustedParents(exe); err != nil {
			return err
		}
	}
	statePath := installDir + "/state.json"
	info, err := os.Lstat(statePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return fmt.Errorf("缺少标准安装记录或权限不符：%s", statePath)
	}
	var state struct {
		BinaryHash   string `json:"binary_hash"`
		CreatingUser bool   `json:"creating_user"`
	}
	data, err := os.ReadFile(statePath)
	if err != nil || json.Unmarshal(data, &state) != nil || len(state.BinaryHash) != 64 || strings.Trim(state.BinaryHash, "0123456789abcdef") != "" {
		return errors.New("本机未找到标准自助 Agent 安装记录")
	}
	hasUnit, err := installedUnit()
	if err != nil {
		return err
	}
	hasLink, err := installedBootLink()
	if err != nil {
		return err
	}
	props, err := unitProperties(ctx)
	if err != nil {
		return err
	}

	plan, err := buildPurgePlan(state.CreatingUser)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "本机 tinymonitor Agent 完全卸载清单")
	if hasLink {
		fmt.Fprintln(out, "将删除开机链接", bootLink)
	}
	if hasUnit {
		fmt.Fprintln(out, "将删除服务文件", unitPath)
	}
	if hasBinary {
		fmt.Fprintln(out, "将删除程序", agentBinary)
	}
	for _, path := range plan.files {
		fmt.Fprintln(out, "将删除文件", path)
	}
	for _, path := range plan.dirs {
		fmt.Fprintln(out, "将删除目录", path)
	}
	if plan.account.uid != "" {
		fmt.Fprintln(out, "将删除专用用户 tinyprobe，UID", plan.account.uid)
	}
	if plan.account.gid != "" {
		fmt.Fprintln(out, "将删除专用组 tinyprobe，GID", plan.account.gid)
	}
	if plan.pingNote != "" {
		fmt.Fprintln(out, plan.pingNote)
	}
	fmt.Fprintln(out, "保留同机 Hub、Web、测速服务、Hub 节点历史及接入资格。系统共用软件包和系统日志由操作系统管理。")
	if !apply {
		fmt.Fprintln(out, "本次仅预览。确认清除本机身份和以上项目时，用同一程序执行 uninstall --apply。")
		return nil
	}
	if props["LoadState"] != "not-found" {
		if _, err := agentSystemctl(ctx, "stop", agentUnit); err != nil {
			return err
		}
	}
	if hasLink {
		if err := os.Remove(bootLink); err != nil {
			return err
		}
	}
	if hasUnit {
		if err := os.Remove(unitPath); err != nil {
			return err
		}
	}
	if _, err := agentSystemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	props, err = unitProperties(ctx)
	if err != nil {
		return err
	}
	if props["LoadState"] != "not-found" || props["ActiveState"] != "inactive" {
		return errors.New("systemd 仍能加载或运行 Agent，已保留程序，请核对服务状态后重试")
	}
	if err := plan.restorePing(); err != nil {
		return err
	}
	// 先删已核对的覆盖文件，后删原值记录。中断后仍可判断怎样恢复。
	if slices.Contains(plan.files, pingConfig) {
		if err := os.Remove(pingConfig); err != nil {
			return err
		}
	}
	lockPath := installDir + "/install.lock"
	for _, path := range plan.files {
		if path == statePath || path == lockPath || path == pingConfig {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	for i := len(plan.dirs) - 1; i >= 0; i-- {
		if path := plan.dirs[i]; path != installDir {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	if err := plan.account.remove(ctx); err != nil {
		return err
	}
	// 保留身份来源证明和锁，直到服务、授权、备份及账号均已清理。
	if hasBinary {
		if err := os.Remove(agentBinary); err != nil {
			return err
		}
	}
	for _, path := range []string{statePath, lockPath, installDir} {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "本机 tinymonitor Agent 已完全卸载。重新接入时，请在面板创建新节点并使用新的接入码。")
	return nil
}
