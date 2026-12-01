package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	agentconfig "tinyprobe/internal/agent/config"
)

const targetJournal = installDir + "/targets-add.json"

type targetAddition struct {
	Before []byte             `json:"before"`
	Target agentconfig.Target `json:"target"`
}

func addAgentTarget(ctx context.Context, agentID string, target agentconfig.Target) (bool, error) {
	if os.Geteuid() != 0 {
		return false, errors.New("请在面板所选 VPS 的 root 终端执行")
	}
	lock, err := agentInstallLock()
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := trustedParents(defaultConfigPath); err != nil {
		return false, err
	}
	dir, err := os.OpenFile(agentConfigDir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false, errors.New("Agent 配置正在更新，请稍后重试")
	}

	current, _, err := readTargetFile(defaultConfigPath, agentconfig.MaxConfigBytes)
	if err != nil {
		return false, err
	}
	original, err := agentconfig.Parse(current)
	if err != nil {
		return false, fmt.Errorf("现有 Agent 配置校验失败：%w", err)
	}
	if original.AgentID != agentID {
		return false, fmt.Errorf("节点不匹配。本机是 %s，命令要在 %q 上执行。", original.AgentID, agentID)
	}
	pending := targetAddition{Before: current, Target: target}
	data, info, err := readTargetFile(targetJournal, 2*agentconfig.MaxConfigBytes)
	resume := err == nil
	if resume {
		pending = targetAddition{}
		if info.Mode().Perm() != 0600 || json.Unmarshal(data, &pending) != nil {
			return false, errors.New("上次添加目标的记录无效，请先核对安装记录")
		}
		if pending.Target != target {
			return false, fmt.Errorf("上次添加 %s 尚未完成，请先重跑上一条命令", pending.Target.ID)
		}
		original, err = agentconfig.Parse(pending.Before)
		if err != nil || original.AgentID != agentID {
			return false, errors.New("上次添加目标的记录与本机节点不匹配")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for _, existing := range original.Targets {
		if existing.ID == target.ID {
			if !resume && existing.Address == target.Address {
				return false, nil
			}
			return false, fmt.Errorf("目标 ID %s 已被使用，请换一个 ID", target.ID)
		}
	}

	next, err := appendTargetJSON(pending.Before, target)
	if err != nil {
		return false, err
	}
	cfg, err := agentconfig.Parse(next)
	if err == nil {
		err = cfg.ValidateRuntime()
	}
	if err != nil {
		return false, fmt.Errorf("新增目标校验失败：%w", err)
	}
	configAlreadyWritten := bytes.Equal(current, next)
	if !configAlreadyWritten && !bytes.Equal(current, pending.Before) {
		return false, errors.New("配置在上次操作后已被改动，请先核对配置和安装记录")
	}
	start, err := agentSystemctl(ctx, "show", agentUnit, "--property=ExecStart", "--value")
	if err != nil {
		return false, err
	}
	standard := "{ path=" + agentBinary + " ; argv[]=" + agentBinary + " run --config " + defaultConfigPath
	if !strings.HasPrefix(start, standard+" ;") && !strings.HasPrefix(start, standard+" --skip-routes ;") {
		return false, errors.New("本机 Agent 服务使用其他命令或配置路径，请先核对 systemctl cat tinyprobe-agent")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !resume {
		record, err := json.Marshal(pending)
		if err != nil {
			return false, err
		}
		if err := writeTargetFile(targetJournal, record, 0600, 0); err != nil {
			return false, err
		}
	}
	if !configAlreadyWritten {
		if err := replaceTargetConfig(pending.Before, next); err != nil {
			return false, fmt.Errorf("配置写入未确认，请重跑同一条命令：%w", err)
		}
	}
	if err := restartTargetAgent(ctx); err != nil {
		rollback := replaceTargetConfig(next, pending.Before)
		if rollback == nil {
			rollback = restartTargetAgent(context.WithoutCancel(ctx))
		}
		if rollback != nil {
			return false, fmt.Errorf("Agent 重启和恢复未完成，已保留记录，请核对后重跑同一条命令：%w", errors.Join(err, rollback))
		}
		if clearErr := clearTargetJournal(); clearErr != nil {
			return false, fmt.Errorf("已恢复原配置和服务，请重跑原命令处理记录：%w", errors.Join(err, clearErr))
		}
		return false, fmt.Errorf("新配置未能启动，已恢复原配置和服务：%w", err)
	}
	if err := clearTargetJournal(); err != nil {
		return false, fmt.Errorf("Agent 已重启，安装记录清理未确认，请重跑同一条命令：%w", err)
	}
	return true, nil
}

// Insert into the effective array without rewriting the remaining configuration.
func appendTargetJSON(raw []byte, target agentconfig.Target) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	end := 0
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if name, ok := key.(string); ok && strings.EqualFold(name, "targets") {
			end = int(decoder.InputOffset())
		}
	}
	if end == 0 || raw[end-1] != ']' {
		return nil, errors.New("未找到可追加的 targets 数组")
	}
	record, err := json.MarshalIndent(target, "    ", "  ")
	if err != nil {
		return nil, err
	}
	end--
	prefix := bytes.TrimRight(raw[:end], " \n\r\t")
	next := append([]byte(nil), prefix...)
	next = append(next, ",\n    "...)
	next = append(next, record...)
	return append(next, raw[len(prefix):]...), nil
}

func readTargetFile(name string, limit int) ([]byte, os.FileInfo, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	meta := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || meta.Uid != 0 || meta.Nlink != 1 || info.Mode().Perm()&0022 != 0 || info.Size() > int64(limit) {
		return nil, nil, fmt.Errorf("文件类型、属主、权限或大小不符合要求：%s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if len(data) > limit {
		return nil, nil, fmt.Errorf("文件超过大小限制：%s", name)
	}
	return data, info, err
}

func replaceTargetConfig(before, next []byte) error {
	data, info, err := readTargetFile(defaultConfigPath, agentconfig.MaxConfigBytes)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, before) {
		return errors.New("检测到其他配置更改，已保留现有文件")
	}
	return writeTargetFile(defaultConfigPath, next, info.Mode().Perm(), int(info.Sys().(*syscall.Stat_t).Gid))
}

func writeTargetFile(name string, data []byte, mode os.FileMode, gid int) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	staged := name + ".new-" + hex.EncodeToString(suffix[:])
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	defer f.Close()
	if err := f.Chown(0, gid); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(staged, name); err != nil {
		return err
	}
	return syncTargetDir(filepath.Dir(name))
}

func syncTargetDir(name string) error {
	dir, err := os.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func clearTargetJournal() error {
	if err := os.Remove(targetJournal); err != nil {
		return err
	}
	return syncTargetDir(installDir)
}

func restartTargetAgent(ctx context.Context) error {
	if _, err := agentSystemctl(ctx, "restart", agentUnit); err != nil {
		return err
	}
	_, err := agentSystemctl(ctx, "is-active", "--quiet", agentUnit)
	return err
}
