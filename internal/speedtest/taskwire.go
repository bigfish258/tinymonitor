package speedtest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

const WorkerPath = "/api/speedtest/v1/worker"
const MacPath = "/api/speedtest/v1/mac"
const ClaimPath = "/api/speedtest/v1/claim"

type TaskView struct {
	TargetMbps  int       `json:"target_mbps"`
	TCPOnly     bool      `json:"tcp_only"`
	ID          string    `json:"id"`
	NodeID      string    `json:"node_id"`
	DisplayName string    `json:"display_name"`
	State       string    `json:"state"`
	Protocol    string    `json:"protocol"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Interface   string    `json:"interface,omitempty"`
	TCP         PhaseView `json:"tcp"`
	UDP         PhaseView `json:"udp"`
}
type PhaseView struct {
	State  string  `json:"state"`
	Error  string  `json:"error,omitempty"`
	Result *Result `json:"result,omitempty"`
}
type Phase struct {
	TargetMbps int       `json:"target_mbps"`
	TaskID     string    `json:"task_id"`
	Protocol   string    `json:"protocol"`
	Address    string    `json:"address"`
	Port       int       `json:"port"`
	Password   string    `json:"password"`
	PublicKey  string    `json:"public_key,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
}
type WorkerRequest struct {
	NodeID    string `json:"node_id"`
	TaskID    string `json:"task_id,omitempty"`
	Protocol  string `json:"protocol,omitempty"`
	Event     string `json:"event"`
	PublicKey string `json:"public_key,omitempty"`
	Error     string `json:"error,omitempty"`
}
type WorkerReply struct {
	Phase  *Phase `json:"phase,omitempty"`
	Cancel bool   `json:"cancel"`
}
type ClaimRequest struct {
	Code  string `json:"code"`
	RunID string `json:"run_id"`
}
type ClaimReply struct {
	TaskID string `json:"task_id"`
	Token  string `json:"token"`
}
type MacRequest struct {
	TaskID    string  `json:"task_id"`
	Event     string  `json:"event"`
	Protocol  string  `json:"protocol,omitempty"`
	Interface string  `json:"interface,omitempty"`
	Result    *Result `json:"result,omitempty"`
	Error     string  `json:"error,omitempty"`
}
type MacReply struct {
	Task  TaskView `json:"task"`
	Phase *Phase   `json:"phase,omitempty"`
}

// 独立 worker 仅签名这一个固定路径，不复用监控节点的密钥。
func WorkerSignature(secret, timestamp, nonce string, body []byte) string {
	key, err := hex.DecodeString(secret)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("POST\n" + WorkerPath + "\n" + timestamp + "\n" + nonce + "\n"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
