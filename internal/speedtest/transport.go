package speedtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type transport struct {
	origin string
	client *http.Client
}

func newTransport(origin string, client *http.Client) (*transport, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("Hub 必须使用 HTTPS 根地址")
	}
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	c.Timeout = 10 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &transport{origin: "https://" + u.Host, client: &c}, nil
}

func randomID() (string, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

func (t *transport) post(ctx context.Context, path string, value, reply any, token, secret string) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", t.origin+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if secret != "" {
		nonce, err := randomID()
		if err != nil {
			return err
		}
		stamp := strconv.FormatInt(time.Now().Unix(), 10)
		signature := WorkerSignature(secret, stamp, nonce, body)
		if signature == "" {
			return errors.New("无效 worker 密钥")
		}
		req.Header.Set("X-TinyProbe-Time", stamp)
		req.Header.Set("X-TinyProbe-Nonce", nonce)
		req.Header.Set("X-TinyProbe-Signature", signature)
	}
	res, err := t.client.Do(req)
	if err != nil {
		return errors.New("Hub 连接失败")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("Hub 拒绝请求")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(data) > 65536 {
		return errors.New("Hub 响应无效")
	}
	if err := json.Unmarshal(data, reply); err != nil {
		return errors.New("Hub 响应无效")
	}
	return nil
}

func pause(ctx context.Context, delay time.Duration) error {
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// 重传只复用同一个请求摘要，不再次执行测试。
func retryPost(ctx context.Context, t *transport, path string, value, reply any, token, secret string) error {
	var err error
	for i := 0; i < 3; i++ {
		err = t.post(ctx, path, value, reply, token, secret)
		if err == nil {
			return nil
		}
		if pause(ctx, time.Second) != nil {
			return ctx.Err()
		}
	}
	return err
}
