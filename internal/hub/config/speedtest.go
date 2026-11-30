package config

import (
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"path/filepath"

	"tinyprobe/internal/protocol"
)

type Speedtest struct {
	ReleaseDir string          `json:"release_dir"`
	Nodes      []SpeedtestNode `json:"nodes"`
}
type SpeedtestNode struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Address     string `json:"address"`
	Port        int    `json:"port"`
	SecretFile  string `json:"secret_file"`
}

func (s Speedtest) Validate() error {
	if !filepath.IsAbs(s.ReleaseDir) || filepath.Clean(s.ReleaseDir) != s.ReleaseDir || len(s.Nodes) == 0 || len(s.Nodes) > 32 {
		return errors.New("speedtest requires a local release directory and 1-32 opt-in nodes")
	}
	ids := map[string]bool{}
	for _, n := range s.Nodes {
		addr, err := netip.ParseAddr(n.Address)
		if err != nil || !addr.Is4() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsPrivate() || addr.IsLoopback() || !protocol.ValidIdentifier(n.ID) || ids[n.ID] || n.Port < 1024 || n.Port > 65535 || !filepath.IsAbs(n.SecretFile) || filepath.Clean(n.SecretFile) != n.SecretFile || len(n.DisplayName) > 160 {
			return errors.New("invalid opt-in speedtest node")
		}
		ids[n.ID] = true
	}
	return nil
}
func (n SpeedtestNode) ReadSecret() (string, error) {
	info, err := os.Lstat(n.SecretFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128 {
		return "", errors.New("speedtest worker key requires a private regular file")
	}
	data, err := os.ReadFile(n.SecretFile)
	if err != nil {
		return "", errors.New("speedtest worker key unavailable")
	}
	// 允许专用文件末尾换行，禁止其他多余内容。
	if len(data) == 65 && data[64] == '\n' {
		data = data[:64]
	}
	key, err := hex.DecodeString(string(data))
	if err != nil || len(key) != 32 {
		return "", errors.New("invalid speedtest worker key")
	}
	return string(data), nil
}
