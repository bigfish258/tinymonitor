package speedtest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type WorkerConfig struct {
	Hub        string       `json:"hub"`
	NodeID     string       `json:"node_id"`
	Secret     string       `json:"secret"`
	Executable string       `json:"executable"`
	Address    string       `json:"address"`
	Port       int          `json:"port"`
	StateFile  string       `json:"state_file"`
	TempRoot   string       `json:"temp_root"`
	HTTPClient *http.Client `json:"-"`
}

type workerState struct {
	StartedAt time.Time       `json:"started_at"`
	TaskID    string          `json:"task_id"`
	Phases    map[string]bool `json:"phases"`
}

func saveWorkerState(path string, state workerState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".speedtest-state-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(name, path)
}

func RunWorker(ctx context.Context, config WorkerConfig) error {
	secret, err := hex.DecodeString(config.Secret)
	if err != nil || len(secret) != 32 || config.NodeID == "" || !filepath.IsAbs(config.StateFile) || filepath.Clean(config.StateFile) != config.StateFile {
		return errors.New("worker 配置无效")
	}
	t, err := newTransport(config.Hub, config.HTTPClient)
	if err != nil {
		return err
	}
	endpoint, err := NewEndpoint(ctx, EndpointConfig{Executable: config.Executable, Address: config.Address, Port: config.Port, TempRoot: config.TempRoot})
	if err != nil {
		return err
	}
	state := workerState{Phases: map[string]bool{}}
	if info, err := os.Lstat(config.StateFile); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("worker 状态文件必须是私有普通文件")
		}
		data, err := os.ReadFile(config.StateFile)
		if err != nil || json.Unmarshal(data, &state) != nil {
			return errors.New("worker 状态文件无效")
		}
		// 重启时保守延长冷却；不恢复上次进程或凭据。
		state.StartedAt = time.Now()
		if err := saveWorkerState(config.StateFile, state); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if state.Phases == nil {
		state.Phases = map[string]bool{}
	}
	activeTask := ""
	for ctx.Err() == nil {
		var reply WorkerReply
		if err := t.post(ctx, WorkerPath, WorkerRequest{NodeID: config.NodeID, Event: "poll"}, &reply, "", config.Secret); err != nil {
			if pause(ctx, 3*time.Second) != nil {
				return ctx.Err()
			}
			continue
		}
		if reply.Phase == nil || reply.Cancel {
			if pause(ctx, 3*time.Second) != nil {
				return ctx.Err()
			}
			continue
		}
		phase := *reply.Phase
		failure := WorkerRequest{NodeID: config.NodeID, TaskID: phase.TaskID, Protocol: phase.Protocol, Event: "failed", Error: "endpoint_failed"}
		key := phase.TaskID + ":" + phase.Protocol
		if !allowedWorkerPhase(config, state, activeTask, phase, time.Now()) {
			if err := retryPost(ctx, t, WorkerPath, failure, &reply, "", config.Secret); err != nil {
				return err
			}
			if pause(ctx, 3*time.Second) != nil {
				return ctx.Err()
			}
			continue
		}
		if phase.TaskID != activeTask {
			state = workerState{StartedAt: time.Now(), TaskID: phase.TaskID, Phases: map[string]bool{}}
			activeTask = phase.TaskID
		}
		state.Phases[key] = true
		if err := saveWorkerState(config.StateFile, state); err != nil {
			return errors.New("无法持久化测速冷却状态")
		}
		phaseCtx, cancel := context.WithDeadline(ctx, phase.ExpiresAt)
		session, err := endpoint.StartRate(phaseCtx, phase.Password, phase.TargetMbps)
		if err != nil {
			cancel()
			if errors.Is(err, ErrCleanupFailed) {
				failure.Error = "cleanup_failed"
			}
			if postErr := retryPost(ctx, t, WorkerPath, failure, &reply, "", config.Secret); postErr != nil {
				return errors.Join(err, postErr)
			}
			if errors.Is(err, ErrCleanupFailed) {
				return err
			}
			continue
		}
		err = t.post(phaseCtx, WorkerPath, WorkerRequest{NodeID: config.NodeID, TaskID: phase.TaskID, Protocol: phase.Protocol, Event: "ready", PublicKey: session.PublicKey}, &reply, "", config.Secret)
		if err != nil || reply.Cancel {
			cancel()
			err = errors.Join(err, session.Stop())
		} else {
			err = watchWorker(phaseCtx, t, config, phase, session)
		}
		cancel()
		finished := WorkerRequest{NodeID: config.NodeID, TaskID: phase.TaskID, Protocol: phase.Protocol, Event: "finished"}
		if errors.Is(err, ErrCleanupFailed) {
			finished.Error = "cleanup_failed"
		} else if err != nil {
			finished.Error = "endpoint_failed"
		}
		if postErr := retryPost(ctx, t, WorkerPath, finished, &reply, "", config.Secret); postErr != nil {
			return errors.Join(err, postErr)
		}
		if errors.Is(err, ErrCleanupFailed) {
			return err
		}
	}
	return ctx.Err()
}

func allowedWorkerPhase(config WorkerConfig, state workerState, activeTask string, phase Phase, now time.Time) bool {
	return ValidRate(phase.TargetMbps) && phase.TaskID != "" && (phase.Protocol == "TCP" || phase.Protocol == "UDP") && phase.Address == config.Address && phase.Port == config.Port && phase.ExpiresAt.After(now) && phase.ExpiresAt.Sub(now) <= EndpointLifetime && !state.Phases[phase.TaskID+":"+phase.Protocol] && (phase.TaskID == activeTask || now.Sub(state.StartedAt) >= 5*time.Minute)
}

func watchWorker(ctx context.Context, t *transport, config WorkerConfig, phase Phase, session *Session) error {
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return session.Stop()
		case <-ticker.C:
			var reply WorkerReply
			if err := t.post(ctx, WorkerPath, WorkerRequest{NodeID: config.NodeID, TaskID: phase.TaskID, Protocol: phase.Protocol, Event: "poll"}, &reply, "", config.Secret); err != nil {
				return errors.Join(err, session.Stop())
			}
			if reply.Cancel {
				return session.Stop()
			}
		}
	}
}

type MacConfig struct {
	Hub        string
	Executable string
	TempRoot   string
	HTTPClient *http.Client
	PhaseError func(string, error)
}

func terminal(state string) bool {
	return state == "complete" || state == "failed" || state == "cancelled" || state == "expired" || state == "partial"
}

func RunMac(ctx context.Context, config MacConfig, code, networkInterface string) (TaskView, error) {
	if code == "" || !interfacePattern.MatchString(networkInterface) {
		return TaskView{}, errors.New("请输入接入码和本机网卡")
	}
	if err := CheckExecutable(ctx, config.Executable); err != nil {
		return TaskView{}, err
	}
	t, err := newTransport(config.Hub, config.HTTPClient)
	if err != nil {
		return TaskView{}, err
	}
	runID, err := randomID()
	if err != nil {
		return TaskView{}, err
	}
	var claim ClaimReply
	if err := retryPost(ctx, t, ClaimPath, ClaimRequest{Code: code, RunID: runID}, &claim, "", ""); err != nil {
		return TaskView{}, err
	}
	if claim.TaskID == "" || claim.Token == "" {
		return TaskView{}, errors.New("接入响应无效")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var initial MacReply
	if err := retryPost(ctx, t, MacPath, MacRequest{TaskID: claim.TaskID, Event: "start", Interface: networkInterface}, &initial, claim.Token, ""); err != nil {
		return initial.Task, err
	}
	seen := map[string]bool{}
	for ctx.Err() == nil {
		var reply MacReply
		request := MacRequest{TaskID: claim.TaskID, Event: "status"}
		if err := t.post(ctx, MacPath, request, &reply, claim.Token, ""); err != nil {
			return reply.Task, err
		}
		if reply.Task.ID != claim.TaskID {
			return TaskView{}, errors.New("任务身份不一致")
		}
		if terminal(reply.Task.State) {
			return reply.Task, nil
		}
		if reply.Phase == nil {
			if pause(ctx, 3*time.Second) != nil {
				return reply.Task, ctx.Err()
			}
			continue
		}
		phase := *reply.Phase
		if phase.TaskID != claim.TaskID || seen[phase.Protocol] || (phase.Protocol != "TCP" && phase.Protocol != "UDP") {
			return reply.Task, errors.New("任务阶段重复或无效")
		}
		seen[phase.Protocol] = true
		if phase.Protocol == "UDP" && !seen["TCP"] && reply.Task.TCP.State != "failed" {
			return reply.Task, errors.New("测速顺序无效")
		}
		if err := retryPost(ctx, t, MacPath, MacRequest{TaskID: claim.TaskID, Protocol: phase.Protocol, Event: "running"}, &reply, claim.Token, ""); err != nil {
			var status MacReply
			if statusErr := t.post(ctx, MacPath, request, &status, claim.Token, ""); statusErr == nil {
				phaseState := status.Task.TCP.State
				if phase.Protocol == "UDP" {
					phaseState = status.Task.UDP.State
				}
				if phaseState == "failed" || terminal(status.Task.State) || status.Task.State == "cancelling" {
					continue
				}
			}
			return reply.Task, err
		}
		if terminal(reply.Task.State) || reply.Task.State == "cancelling" {
			continue
		}
		runCtx, stop := context.WithDeadline(ctx, phase.ExpiresAt)
		monitorDone := make(chan struct{})
		var interruptedState string
		go func() {
			defer close(monitorDone)
			for pause(runCtx, 3*time.Second) == nil {
				var status MacReply
				err := t.post(runCtx, MacPath, request, &status, claim.Token, "")
				phaseState := status.Task.TCP.State
				if phase.Protocol == "UDP" {
					phaseState = status.Task.UDP.State
				}
				if err != nil || terminal(status.Task.State) || status.Task.State == "cancelling" || phaseState == "failed" {
					interruptedState = status.Task.State
					stop()
					return
				}
			}
		}()
		result, runErr := RunClient(runCtx, ClientConfig{TargetMbps: phase.TargetMbps, Executable: config.Executable, Address: phase.Address, Port: phase.Port, Protocol: phase.Protocol, Interface: networkInterface, PublicKey: phase.PublicKey, Password: phase.Password, TempRoot: config.TempRoot})
		if runErr != nil && config.PhaseError != nil {
			config.PhaseError(phase.Protocol, runErr)
		}
		stop()
		<-monitorDone
		if terminal(interruptedState) || interruptedState == "cancelling" {
			continue
		}
		upload := MacRequest{TaskID: claim.TaskID, Protocol: phase.Protocol, Event: "result", Result: &result}
		if runErr != nil {
			upload.Event = "fail"
			upload.Result = nil
			upload.Error = "client_failed"
			if errors.Is(runErr, ErrInvalidResult) {
				upload.Error = "invalid_result"
			}
			if errors.Is(runErr, context.DeadlineExceeded) {
				upload.Error = "client_timeout"
			}
			if errors.Is(runErr, ErrCleanupFailed) {
				upload.Error = "cleanup_failed"
			}
		}
		if err := retryPost(ctx, t, MacPath, upload, &reply, claim.Token, ""); err != nil {
			return reply.Task, err
		}
		if errors.Is(runErr, ErrCleanupFailed) {
			return reply.Task, runErr
		}
	}
	return TaskView{}, ctx.Err()
}
