//go:build linux

package main

import (
	"context"
	"crypto/x509"
	"time"

	"tinyprobe/internal/agent/collect"
	"tinyprobe/internal/agent/probe"
	"tinyprobe/internal/agent/transport"
)

func platformDependencies() dependencies {
	prober, err := probe.NewLinuxProber()
	return dependencies{
		collector:     collect.NewLinuxCollector(),
		prober:        prober,
		sampler:       prober,
		doctor:        linuxDoctorEnvironment{},
		now:           time.Now,
		initErr:       err,
		observeEgress: probe.ObserveEgressIPv4,
	}
}

type linuxDoctorEnvironment struct{}

func (linuxDoctorEnvironment) Executables() (string, string, error) {
	return probe.LinuxExecutables()
}

func (linuxDoctorEnvironment) CheckHubTLS(ctx context.Context, hubURL string, roots *x509.CertPool) error {
	checkContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return transport.CheckHubTLS(checkContext, hubURL, roots)
}
