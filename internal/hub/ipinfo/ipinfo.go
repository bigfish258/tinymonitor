// Package ipinfo enriches only IPs selected from stored route snapshots.
// The UI never supplies an arbitrary lookup URL or destination IP to this service.
package ipinfo

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

type Info struct {
	Status    string     `json:"status"`
	ASN       uint32     `json:"asn,omitempty"`
	Network   string     `json:"network,omitempty"`
	ISP       string     `json:"isp,omitempty"`
	Country   string     `json:"country,omitempty"`
	Region    string     `json:"region,omitempty"`
	City      string     `json:"city,omitempty"`
	Source    string     `json:"source,omitempty"`
	QueriedAt *time.Time `json:"queried_at,omitempty"`
}
type entry struct {
	info    Info
	expires time.Time
	pending bool
}
type Service struct {
	mu           sync.Mutex
	cache        map[string]entry
	queue        chan string
	client       *http.Client
	now          func() time.Time
	window       time.Time
	attempts     int
	blockedUntil time.Time
}

var reserved = func() []netip.Prefix {
	var result []netip.Prefix
	for _, cidr := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3", "192.88.99.0/24", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		result = append(result, netip.MustParsePrefix(cidr))
	}
	return result
}()

func PublicIP(raw string) (string, bool) {
	ip, err := netip.ParseAddr(raw)
	if err != nil || ip.Zone() != "" {
		return "", false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip)) {
		return "", false
	}
	for _, prefix := range reserved {
		if prefix.Contains(ip) {
			return "", false
		}
	}
	return ip.String(), true
}

func New(ctx context.Context) *Service {
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, MaxIdleConns: 1, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || host != "ipwho.is" || port != "443" {
			return nil, errors.New("unexpected lookup host")
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, errors.New("lookup DNS unavailable")
		}
		for _, ip := range ips {
			if _, ok := PublicIP(ip.String()); !ok {
				return nil, errors.New("nonpublic lookup host")
			}
		}
		var dialer net.Dialer
		for _, ip := range ips {
			if connection, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port)); err == nil {
				return connection, nil
			}
		}
		return nil, errors.New("lookup connection unavailable")
	}
	service := &Service{cache: make(map[string]entry), queue: make(chan string, 64), now: time.Now,
		client: &http.Client{Transport: transport, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	go service.run(ctx)
	return service
}

// Lookup never waits for a network call. Cache and queue stay bounded.
func (s *Service) Lookup(raw string) Info {
	ip, ok := PublicIP(raw)
	if !ok {
		return Info{Status: "nonpublic"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	previous, exists := s.cache[ip]
	if exists && (previous.pending || now.Before(previous.expires)) {
		return previous.info
	}
	if !exists && len(s.cache) >= 512 {
		var oldest string
		var expiry time.Time
		for key, value := range s.cache {
			if !value.pending && (oldest == "" || value.expires.Before(expiry)) {
				oldest, expiry = key, value.expires
			}
		}
		if oldest == "" {
			return Info{Status: "busy"}
		}
		delete(s.cache, oldest)
	}
	if previous.info.ASN != 0 {
		previous.info.Status = "stale"
	} else {
		previous.info = Info{Status: "pending"}
	}
	select {
	case s.queue <- ip:
		previous.pending = true
		s.cache[ip] = previous
	default:
		if !exists {
			previous.info.Status = "busy"
		}
	}
	return previous.info
}

func (s *Service) run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	defer s.client.CloseIdleConnections()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		select {
		case ip := <-s.queue:
			s.process(ctx, ip)
		default:
		}
	}
}

func (s *Service) process(ctx context.Context, ip string) {
	now := s.now()
	s.mu.Lock()
	if s.window.IsZero() || now.Sub(s.window) >= 24*time.Hour {
		s.window, s.attempts = now, 0
	}
	allowed := s.attempts < 400 && !now.Before(s.blockedUntil)
	if allowed {
		s.attempts++
	}
	s.mu.Unlock()
	info := Info{Status: "quota"}
	ttl := 10 * time.Minute
	if allowed {
		var throttled bool
		info, throttled = s.fetch(ctx, ip)
		if info.Status == "ready" {
			ttl = 24 * time.Hour
		}
		if throttled {
			s.mu.Lock()
			s.blockedUntil = now.Add(24 * time.Hour)
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.cache[ip]
	if info.Status != "ready" && previous.info.ASN != 0 {
		info = previous.info
		info.Status = "stale"
	}
	s.cache[ip] = entry{info: info, expires: now.Add(ttl)}
}

func (s *Service) fetch(ctx context.Context, ip string) (Info, bool) {
	unknown := Info{Status: "unavailable"}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ipwho.is/"+ip+"?fields=success,ip,country,region,city,connection&lang=zh-CN", nil)
	if err != nil {
		return unknown, false
	}
	response, err := s.client.Do(request)
	if err != nil {
		return unknown, false
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return unknown, response.StatusCode == 429
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, 16*1024+1))
	if err != nil || len(payload) > 16*1024 {
		return unknown, false
	}
	var data struct {
		Success                   bool
		IP, Country, Region, City string
		Connection                struct {
			ASN      uint32
			Org, ISP string
		}
	}
	if json.Unmarshal(payload, &data) != nil || !data.Success {
		return unknown, false
	}
	returned, ok := PublicIP(data.IP)
	if !ok || returned != ip {
		return unknown, false
	}
	for _, value := range []string{data.Country, data.Region, data.City, data.Connection.Org, data.Connection.ISP} {
		if len([]rune(value)) > 160 || strings.ContainsAny(value, "\x00\r\n") {
			return unknown, false
		}
	}
	now := s.now().UTC()
	return Info{Status: "ready", ASN: data.Connection.ASN, Network: data.Connection.Org, ISP: data.Connection.ISP, Country: data.Country, Region: data.Region, City: data.City, Source: "ipwho.is", QueriedAt: &now}, false
}
