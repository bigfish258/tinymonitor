//go:build linux

package probe

import (
	"net"
	"time"
)

var linuxPingAllowlist = []string{
	"/usr/bin/ping",
	"/bin/ping",
}

var linuxTracerouteAllowlist = []string{
	"/usr/bin/traceroute",
	"/bin/traceroute",
	"/usr/sbin/traceroute",
	"/sbin/traceroute",
}

func NewLinuxProber() (*CommandProber, error) {
	pingPath, traceroutePath, err := LinuxExecutables()
	if err != nil {
		return nil, err
	}
	return NewCommandProber(OSCommandExecutor{}, net.DefaultResolver, pingPath, traceroutePath, 12, time.Now), nil
}

func LinuxExecutables() (pingPath, traceroutePath string, err error) {
	pingPath, err = FindExecutable(linuxPingAllowlist)
	if err != nil {
		return "", "", err
	}
	traceroutePath, _ = FindExecutable(linuxTracerouteAllowlist)
	return pingPath, traceroutePath, nil
}
