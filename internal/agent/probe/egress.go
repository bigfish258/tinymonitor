package probe

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
	"tinyprobe/internal/protocol"
)

const egressSource = protocol.EgressSource

// EgressObservation 只代表该查询服务在本次请求中看到的 IPv4 出口。
type EgressObservation = protocol.EgressObservation

func publicEgressIPv4(ip netip.Addr) bool {
	return protocol.PublicEgressIPv4(ip)
}

// ObserveEgressIPv4 不使用系统代理，不重试，不接受自定义目标或回退地址。
func ObserveEgressIPv4(ctx context.Context) (EgressObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			if address != "api.ipify.org:443" {
				return nil, errors.New("unexpected egress query host")
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", "api.ipify.org")
			if err != nil || len(ips) == 0 {
				return nil, errors.New("egress query DNS unavailable")
			}
			for _, ip := range ips {
				if !publicEgressIPv4(ip) {
					return nil, errors.New("nonpublic egress query host")
				}
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ips[0].String(), "443"))
		},
	}
	defer transport.CloseIdleConnections()
	return observeEgress(ctx, &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
}

func observeEgress(ctx context.Context, client *http.Client) (EgressObservation, error) {
	result := EgressObservation{Status: "unavailable", Source: egressSource, ObservedAt: time.Now().UTC()}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, egressSource, nil)
	if err != nil {
		return result, errors.New("egress request unavailable")
	}
	response, err := client.Do(request)
	if err != nil {
		return result, errors.New("egress query unavailable or timed out")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result, errors.New("egress source returned non-success status")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 257))
	if err != nil || len(body) > 256 {
		return result, errors.New("egress response unreadable or too large")
	}
	var payload struct {
		IP string `json:"ip"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return result, errors.New("invalid egress response")
	}
	ip, err := netip.ParseAddr(payload.IP)
	if err != nil || !publicEgressIPv4(ip) {
		return result, errors.New("egress response is not a public IPv4 address")
	}
	result.Status, result.IP, result.ObservedAt = "ready", ip.String(), time.Now().UTC()
	return result, nil
}
