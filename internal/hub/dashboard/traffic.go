package dashboard

import (
	_ "embed"
	"errors"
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

func (handler *Handler) serveTraffic(response http.ResponseWriter, request *http.Request, nodeID string) {
	days, err := strconv.Atoi(request.URL.Query().Get("days"))
	if err != nil || days != 1 && days != 7 && days != 30 || nodeID == "" && days != 1 {
		writeAPIError(response, "days must be 1 for overview, or 1, 7, 30 for a node", http.StatusBadRequest)
		return
	}
	now := handler.currentTime()
	if nodeID == "" {
		nodes, err := handler.store.AllTraffic(request.Context(), now)
		if err != nil {
			writeAPIError(response, "traffic unavailable", http.StatusServiceUnavailable)
			return
		}
		if nodes == nil {
			nodes = []storage.TrafficReport{}
		}
		writeJSON(response, request, http.StatusOK, struct {
			GeneratedAt time.Time               `json:"generated_at"`
			Nodes       []storage.TrafficReport `json:"nodes"`
		}{now, nodes})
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
