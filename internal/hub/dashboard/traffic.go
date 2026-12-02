package dashboard

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

//go:embed traffic/traffic.js
var trafficJS string

//go:embed traffic/traffic.css
var trafficCSS string

// ServeOverviewTrafficWithCycles is mounted only behind the dashboard web session.
func (handler *Handler) ServeOverviewTrafficWithCycles(response http.ResponseWriter, request *http.Request) {
	setSecurityHeaders(response)
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	handler.serveTraffic(response, request, "", true)
}

func (handler *Handler) serveTraffic(response http.ResponseWriter, request *http.Request, nodeID string, includeCycles bool) {
	days, err := strconv.Atoi(request.URL.Query().Get("days"))
	if err != nil || days != 1 && days != 7 && days != 30 || nodeID == "" && days != 1 {
		writeAPIError(response, "days must be 1 for overview, or 1, 7, 30 for a node", http.StatusBadRequest)
		return
	}
	now := handler.currentTime()
	if nodeID == "" {
		ctx := request.Context()
		nodes, err := handler.store.AllTraffic(ctx, now)
		if err != nil {
			writeAPIError(response, "traffic unavailable", http.StatusServiceUnavailable)
			return
		}
		if nodes == nil {
			nodes = []storage.TrafficReport{}
		}
		overview := struct {
			GeneratedAt time.Time                             `json:"generated_at"`
			Nodes       []storage.TrafficReport               `json:"nodes"`
			Cycles      map[string]storage.TrafficCycleReport `json:"cycles,omitempty"`
		}{GeneratedAt: now, Nodes: nodes}
		if includeCycles {
			// A failed cycle read must not obscure daily totals.
			if cycles, err := handler.store.AllTrafficCycles(ctx, now); err == nil {
				overview.Cycles = cycles
			}
		}
		writeJSON(response, request, http.StatusOK, overview)
		return
	}
	if !protocol.ValidIdentifier(nodeID) {
		writeAPIError(response, "invalid node id", http.StatusBadRequest)
		return
	}
	report, err := handler.store.Traffic(request.Context(), nodeID, now, days)
	if errors.Is(err, storage.ErrNodeNotFound) {
		writeAPIError(response, "node not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeAPIError(response, "traffic unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(response, request, http.StatusOK, report)
}

func trafficNodePath(path string) (string, bool) {
	const prefix = "/api/ui/v1/nodes/"
	if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, "/traffic") {
		return strings.TrimSuffix(strings.TrimPrefix(path, prefix), "/traffic"), true
	}
	return "", false
}

// ServeTrafficCycle is mounted only behind the same web session and Origin checks as appearance settings.
func (handler *Handler) ServeTrafficCycle(response http.ResponseWriter, request *http.Request) {
	nodeID := strings.TrimPrefix(request.URL.Path, "/api/admin/v1/traffic-cycle/")
	if !protocol.ValidIdentifier(nodeID) {
		writeAPIError(response, "节点 ID 无效。", http.StatusBadRequest)
		return
	}
	var report storage.TrafficCycleReport
	var err error
	ctx, now := request.Context(), handler.currentTime()
	switch request.Method {
	case http.MethodGet:
		report, err = handler.store.TrafficCycle(ctx, nodeID, now)
	case http.MethodPut:
		kind, _, _ := mime.ParseMediaType(request.Header.Get("Content-Type"))
		decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, 2048))
		decoder.DisallowUnknownFields()
		var settings storage.TrafficCycleSettings
		if kind != "application/json" || decoder.Decode(&settings) != nil || decoder.Decode(new(any)) != io.EOF {
			writeAPIError(response, "套餐设置格式无效。", http.StatusBadRequest)
			return
		}
		report, err = handler.store.SaveTrafficCycle(ctx, nodeID, now, settings)
	default:
		response.Header().Set("Allow", "GET, PUT")
		writeAPIError(response, "不支持此操作。", http.StatusMethodNotAllowed)
		return
	}
	var invalid storage.TrafficCycleSettingsError
	switch {
	case errors.Is(err, storage.ErrNodeNotFound):
		writeAPIError(response, "找不到此节点。", http.StatusNotFound)
	case errors.As(err, &invalid):
		writeAPIError(response, invalid.Error(), http.StatusBadRequest)
	case err != nil:
		writeAPIError(response, "暂时无法读取或保存套餐设置。", http.StatusServiceUnavailable)
	default:
		writeJSON(response, request, http.StatusOK, report)
	}
}
