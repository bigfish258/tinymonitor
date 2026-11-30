package speedtasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Hub 启动前检查固定的 Mac 发行文件，缺包时不展示不可执行的安装命令。
func CheckRelease(dir, origin string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("测速发行目录无效")
	}
	manifestPath := filepath.Join(dir, "release.json")
	info, err = os.Lstat(manifestPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2048 {
		return errors.New("测速发行清单无效")
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var manifest struct {
		Origin string            `json:"origin"`
		Files  map[string]string `json:"files"`
	}
	if json.Unmarshal(data, &manifest) != nil || manifest.Origin != origin {
		return errors.New("测速发行来源不匹配")
	}
	for _, name := range []string{"run-mac.sh", "tinyprobe-speedtest-darwin-arm64", "tinyprobe-speedtest-darwin-amd64"} {
		path := filepath.Join(dir, name)
		info, err = os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 32<<20 {
			return errors.New("测速发行文件缺失或过大")
		}
		bytes, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(bytes)
		if hex.EncodeToString(sum[:]) != manifest.Files[name] {
			return errors.New("测速发行文件校验失败")
		}
	}
	return nil
}
