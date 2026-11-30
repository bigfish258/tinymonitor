//go:build linux

package collect

import (
	"os"
	"syscall"
	"time"
)

type osFileReader struct{}

func (osFileReader) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func NewLinuxCollector() Collector {
	return NewProcCollector(osFileReader{}, linuxDiskUsage, 200*time.Millisecond, time.Now)
}

func linuxDiskUsage(path string) (uint64, uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, err
	}
	blockSize := uint64(stat.Bsize)
	total := stat.Blocks * blockSize
	free := stat.Bfree * blockSize
	return total - free, total, nil
}
