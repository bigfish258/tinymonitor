package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const (
	agentConfigDir = "/etc/tinyprobe"
	upgradeDir     = "/etc/tinyprobe-upgrade"
	noticeDir      = "/usr/local/share/doc/tinyprobe-agent"
	pingBefore     = installDir + "/ping-group-range.before"
	pingConfig     = "/etc/sysctl.d/90-tinyprobe-ping.conf"
	pingRuntime    = "/proc/sys/net/ipv4/ping_group_range"
)

// 只接受安装、配置和升级流程使用的文件，包括原子写入的临时文件。
var (
	tempSuffix     = regexp.MustCompile(`\.new-[a-f0-9]{16}$`)
	configFile     = regexp.MustCompile(`^(rejoin-[a-f0-9]{32}/)?(agent\.json|agent\.key|hub-ca\.pem)$`)
	rejoinFolder   = regexp.MustCompile(`^rejoin-[a-f0-9]{32}$`)
	regionBackup   = regexp.MustCompile(`^agent\.json\.before-regions\.[A-Za-z0-9]{8}$`)
	regionWork     = regexp.MustCompile(`^\.region-update\.[A-Za-z0-9]{8}$`)
	installFile    = regexp.MustCompile(`^(state\.json|install\.lock|ping-group-range\.before|targets-add\.json|rejoin\.json|rejoin-history-[a-f0-9]{32}\.json|state\.before-code-[a-f0-9]{16}\.json)$`)
	upgradeVersion = regexp.MustCompile(`^[0-9]{8}(-[a-zA-Z0-9]+)*$`)
)

type serviceAccount struct {
	uid, gid string
}

func agentAccount(created bool) (serviceAccount, error) {
	var a serviceAccount
	passwd, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return a, err
	}
	groups, err := os.ReadFile("/etc/group")
	if err != nil {
		return a, err
	}
	for _, line := range strings.Split(string(groups), "\n") {
		g := strings.Split(line, ":")
		if len(g) == 4 && g[0] == "tinyprobe" {
			if !created || g[2] == "" || g[2] == "0" || g[3] != "" && g[3] != "tinyprobe" {
				return a, errors.New("tinyprobe 组来源不明或还有其他成员")
			}
			a.gid = g[2]
		}
	}
	for _, line := range strings.Split(string(passwd), "\n") {
		u := strings.Split(line, ":")
		if len(u) != 7 {
			continue
		}
		if u[0] == "tinyprobe" {
			if !created || u[2] == "" || u[2] == "0" || u[3] != a.gid || u[5] != "/nonexistent" || u[6] != "/usr/sbin/nologin" {
				return a, errors.New("tinyprobe 用户与安装时创建的专用账号不符")
			}
			a.uid = u[2]
		} else if u[3] == a.gid {
			return a, errors.New("其他用户正在使用 tinyprobe 主组，请先核对")
		}
	}
	return a, nil
}

func (a serviceAccount) remove(ctx context.Context) error {
	for _, item := range []struct{ id, tool string }{{a.uid, "userdel"}, {a.gid, "groupdel"}} {
		if item.id == "" {
			continue
		}
		if item.tool == "groupdel" {
			current, err := agentAccount(true)
			if err != nil {
				return err
			}
			if current.gid == "" {
				continue
			} // Debian 的 userdel 通常也会移除同名私有组。
			if current.gid != item.id {
				return errors.New("tinyprobe 组在卸载期间发生变化")
			}
		}
		cmd := exec.CommandContext(ctx, "/usr/sbin/"+item.tool, "tinyprobe")
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
		if msg, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s tinyprobe: %w (%s)", item.tool, err, strings.TrimSpace(string(msg)))
		}
	}
	remaining, err := agentAccount(true)
	if err == nil && remaining != (serviceAccount{}) {
		return errors.New("tinyprobe 专用账号仍存在")
	}
	return err
}

type purgePlan struct {
	files, dirs []string
	mounts      map[string]bool
	account     serviceAccount
	restore     string
	pingNote    string
}

func managedEntry(root, rel string, directory bool) bool {
	if rel == "." {
		return directory
	}
	if !directory {
		rel = tempSuffix.ReplaceAllString(rel, "")
	}
	switch root {
	case agentConfigDir:
		dir, file, nested := strings.Cut(rel, "/")
		if regionWork.MatchString(dir) {
			return !nested && directory || !directory && file == "candidate"
		}
		if directory {
			return rejoinFolder.MatchString(rel)
		}
		return configFile.MatchString(rel) || regionBackup.MatchString(rel)
	case installDir:
		return !directory && installFile.MatchString(rel)
	case upgradeDir:
		version, file, nested := strings.Cut(rel, "/")
		if !upgradeVersion.MatchString(version) {
			return false
		}
		if directory {
			return !nested
		}
		return nested && (file == "state.json" || file == "previous-agent")
	case noticeDir:
		return !directory && rel == "THIRD_PARTY_NOTICES"
	}
	return false
}

func (p *purgePlan) addFile(path string, info fs.FileInfo) error {
	st := info.Sys().(*syscall.Stat_t)
	owner := strconv.FormatUint(uint64(st.Uid), 10)
	agentKey := tempSuffix.ReplaceAllString(filepath.Base(path), "") == "agent.key"
	if !info.Mode().IsRegular() || st.Nlink != 1 || p.mounts[path] || info.Mode().Perm()&0022 != 0 ||
		st.Uid != 0 && !(agentKey && owner == p.account.uid) {
		return fmt.Errorf("文件类型、属主或权限与安装器不符：%s", path)
	}
	p.files = append(p.files, path)
	return nil
}

func (p *purgePlan) addTree(root string) error {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := trustedParents(root); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !managedEntry(root, rel, entry.IsDir()) || p.mounts[path] {
			return fmt.Errorf("发现非标准文件或挂载点，请先核对：%s", path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
				return fmt.Errorf("非标准目录权限：%s", path)
			}
			p.dirs = append(p.dirs, path)
			return nil
		}
		return p.addFile(path, info)
	})
}

// 单独核对升级中断时留在程序旁的暂存文件；不遍历或删除同目录的其他程序。
func (p *purgePlan) collectStaged() error {
	for _, anchor := range []string{agentBinary, unitPath, pingConfig} {
		entries, err := os.ReadDir(filepath.Dir(anchor))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := tempSuffix.ReplaceAllString(e.Name(), "")
			if !(name == filepath.Base(anchor) && name != e.Name()) &&
				!(anchor == agentBinary && strings.HasPrefix(name, ".tinyprobe-agent-upgrade-") &&
					upgradeVersion.MatchString(strings.TrimPrefix(name, ".tinyprobe-agent-upgrade-"))) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			path := filepath.Join(filepath.Dir(anchor), e.Name())
			if err := trustedParents(path); err != nil {
				return err
			}
			if err := p.addFile(path, info); err != nil {
				return err
			}
		}
	}
	return nil
}

func groupRange(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.Fields(string(data))
	if len(v) != 2 {
		return "", fmt.Errorf("ICMP 组范围格式异常：%s", path)
	}
	for i, value := range v {
		n, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return "", fmt.Errorf("ICMP 组范围格式异常：%s", path)
		}
		v[i] = strconv.FormatUint(n, 10)
	}
	return strings.Join(v, " "), nil
}

func (p *purgePlan) checkPing() error {
	info, err := os.Lstat(pingConfig)
	hasConfig := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if hasConfig {
		if err := trustedParents(pingConfig); err != nil {
			return err
		}
		if err := p.addFile(pingConfig, info); err != nil {
			return err
		}
	}
	before, err := groupRange(pingBefore)
	if errors.Is(err, os.ErrNotExist) && !hasConfig {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法确认 Agent 的 ICMP 授权原值：%w", err)
	}
	granted := p.account.gid + " " + p.account.gid
	if hasConfig {
		b, err := os.ReadFile(pingConfig)
		if err != nil {
			return err
		}
		if p.account.gid == "" || strings.TrimSpace(string(b)) != "net.ipv4.ping_group_range = "+granted {
			return fmt.Errorf("ICMP 设置与安装记录不符，请先核对 %s", pingConfig)
		}
	}
	current, err := groupRange(pingRuntime)
	if err != nil {
		return err
	}
	switch current {
	case before:
		p.pingNote = "ICMP 组范围已是安装前的值 " + before
	case granted:
		p.restore = before
		p.pingNote = "将恢复安装前的 ICMP 组范围 " + before
	default:
		p.pingNote = "系统后来调整过 ICMP 范围，保留当前值 " + current
	}
	return nil
}

func (p *purgePlan) restorePing() error {
	if p.restore == "" {
		return nil
	}
	if err := os.WriteFile(pingRuntime, []byte(p.restore+"\n"), 0); err != nil {
		return err
	}
	current, err := groupRange(pingRuntime)
	if err == nil && current != p.restore {
		return errors.New("ICMP 原值恢复后读回不一致")
	}
	return err
}

func buildPurgePlan(created bool) (*purgePlan, error) {
	account, err := agentAccount(created)
	if err != nil {
		return nil, err
	}
	p := &purgePlan{account: account, mounts: map[string]bool{}}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(mounts), "\n") {
		if f := strings.Fields(line); len(f) >= 5 {
			p.mounts[f[4]] = true
		}
	}
	for _, root := range []string{agentConfigDir, installDir, upgradeDir, noticeDir,
		unitPath + ".d", "/run/systemd/system/" + agentUnit + ".d"} {
		if err := p.addTree(root); err != nil {
			return nil, err
		}
	}
	if err := p.collectStaged(); err != nil {
		return nil, err
	}
	if err := p.checkPing(); err != nil {
		return nil, err
	}
	return p, nil
}
