package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"
)

func CheckHubTLS(ctx context.Context, hubURL string, roots *x509.CertPool) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return checkHubTLS(ctx, hubURL, roots, dialer.DialContext)
}

func checkHubTLS(ctx context.Context, hubURL string, roots *x509.CertPool, dialContext func(context.Context, string, string) (net.Conn, error)) error {
	endpoint, err := url.Parse(hubURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return errors.New("Hub URL must be an HTTPS origin")
	}
	if roots == nil {
		return errors.New("Hub CA pool is required")
	}
	port := endpoint.Port()
	if port == "" {
		port = "443"
	}
	connection, err := dialContext(ctx, "tcp", net.JoinHostPort(endpoint.Hostname(), port))
	if err != nil {
		return fmt.Errorf("connect to Hub: %w", err)
	}
	tlsConnection := tls.Client(connection, &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
		ServerName: endpoint.Hostname(),
	})
	defer tlsConnection.Close()
	if err := tlsConnection.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("verify Hub TLS: %w", err)
	}
	return nil
}
