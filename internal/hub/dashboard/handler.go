package dashboard

import (
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tinyprobe/internal/hub/appearance"
	"tinyprobe/internal/hub/capacity"
	"tinyprobe/internal/hub/ipinfo"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

type Handler struct {
	store      *storage.Store
	now        func() time.Time
	IPInfo     interface{ Lookup(string) ipinfo.Info }
	Appearance *appearance.Settings
}

var indexPage = template.Must(template.New("dashboard").Parse(indexHTML))
var onlineTestPage = template.Must(template.New("speedtest").Parse(onlineTestHTML))

func NewHandler(store *storage.Store, now func() time.Time) *Handler {
	return &Handler{store: store, now: now}
}

func (handler *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	setSecurityHeaders(response)
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch request.URL.Path {
	case "/assets/session.js":
		// 旧部署仍由 Nginx 认证；启用网页登录后由外层会话模块提供脚本。
		serveAsset(response, request, "text/javascript; charset=utf-8", "")
	case "/local-test":
		// 旧链接也使用统一导航，前端保留 node 参数及 task hash。
		response.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; img-src 'none'; style-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; object-src 'none'")
		handler.Appearance.ServePage(response, request, indexPage)
	case "/assets/online-test.html":
		handler.Appearance.ServePage(response, request, onlineTestPage)
	case "/assets/online-test.css":
		serveAsset(response, request, "text/css; charset=utf-8", appearance.CSS+onlineTestCSS)
	case "/assets/online-test.mjs":
		serveAsset(response, request, "text/javascript; charset=utf-8", onlineTestJS)
	case "/assets/local-test.css":
		serveAsset(response, request, "text/css; charset=utf-8", localTestCSS)
	case "/assets/local-test.mjs":
		serveAsset(response, request, "text/javascript; charset=utf-8", localTestJS)
	case "/assets/iperf-result.mjs":
		serveAsset(response, request, "text/javascript; charset=utf-8", iperfResultJS)
	case "/":
		handler.Appearance.ServePage(response, request, indexPage)
	case "/assets/appearance.js":
		serveAsset(response, request, "text/javascript; charset=utf-8", appearance.BrowserJS)
	case "/assets/app.js":
		serveAsset(response, request, "text/javascript; charset=utf-8", appJavaScript)
	case "/assets/traffic.js":
		serveAsset(response, request, "text/javascript; charset=utf-8", trafficJS)
	case "/assets/traffic.css":
		serveAsset(response, request, "text/css; charset=utf-8", trafficCSS)
	case "/assets/style.css":
		serveAsset(response, request, "text/css; charset=utf-8", appearance.CSS+styleCSS)
	case "/api/ui/v1/summary":
		handler.serveSummary(response, request)
	case "/api/ui/v1/traffic":
		handler.serveTraffic(response, request, "", false)
	case "/api/ui/v1/compare":
		handler.serveCompare(response, request)
	case "/api/ui/v1/alerts":
		handler.serveAlerts(response, request)
	default:
		if nodeID, ok := trafficNodePath(request.URL.Path); ok {
			if nodeID == "" {
				writeAPIError(response, "invalid node id", http.StatusBadRequest)
				return
			}
			handler.serveTraffic(response, request, nodeID, false)
			return
		}
		if strings.HasPrefix(request.URL.Path, "/api/ui/v1/alerts/") {
			handler.serveAlert(response, request)
			return
		}
		if strings.HasPrefix(request.URL.Path, "/api/ui/v1/nodes/") {
			handler.serveNode(response, request)
			return
		}
		http.NotFound(response, request)
	}
}

func (handler *Handler) serveAlert(response http.ResponseWriter, request *http.Request) {
	identifier := strings.TrimPrefix(request.URL.Path, "/api/ui/v1/alerts/")
	eventID, err := strconv.ParseInt(identifier, 10, 64)
	if err != nil || eventID < 1 {
		writeAPIError(response, "invalid alert event id", http.StatusBadRequest)
		return
	}
	event, err := handler.store.AlertEventByID(request.Context(), eventID)
	if errors.Is(err, storage.ErrAlertEventNotFound) {
		writeAPIError(response, "alert event not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeAPIError(response, "alert unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(response, request, http.StatusOK, event)
}

func (handler *Handler) serveAlerts(response http.ResponseWriter, request *http.Request) {
	state := request.URL.Query().Get("state")
	if state == "" {
		state = "all"
	}
	if state != "all" && state != "active" && state != "recovered" && state != "notification_failed" {
		writeAPIError(response, "state must be one of all, active, recovered, notification_failed", http.StatusBadRequest)
		return
	}
	durations := map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}
	rangeName := request.URL.Query().Get("range")
	if rangeName == "" {
		rangeName = "24h"
	}
	duration, ok := durations[rangeName]
	if !ok {
		writeAPIError(response, "range must be one of 24h, 7d, 30d", http.StatusBadRequest)
		return
	}
	nodeID := request.URL.Query().Get("node")
	if nodeID != "" && !protocol.ValidIdentifier(nodeID) {
		writeAPIError(response, "invalid node id", http.StatusBadRequest)
		return
	}
	now := handler.currentTime()
	events, err := handler.store.AlertEvents(request.Context(), storage.AlertQuery{State: state, NodeID: nodeID, Start: now.Add(-duration), Limit: 200})
	if err != nil {
		writeAPIError(response, "alerts unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(response, request, http.StatusOK, struct {
		GeneratedAt time.Time            `json:"generated_at"`
		State       string               `json:"state"`
		Range       string               `json:"range"`
		NodeID      string               `json:"node_id,omitempty"`
		Events      []storage.AlertEvent `json:"events"`
	}{now, state, rangeName, nodeID, events})
}

func (handler *Handler) serveSummary(response http.ResponseWriter, request *http.Request) {
	now := time.Now().UTC()
	if handler.now != nil {
		now = handler.now().UTC()
	}
	summaries, err := handler.store.AllSummaries(request.Context(), now)
	if err != nil {
		http.Error(response, "summary unavailable", http.StatusServiceUnavailable)
		return
	}
	activeEvents, err := handler.store.AlertEvents(request.Context(), storage.AlertQuery{State: "active", Start: now.Add(-24 * time.Hour), Limit: 500})
	if err != nil {
		writeAPIError(response, "active alerts unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(response, request, http.StatusOK, struct {
		GeneratedAt  time.Time            `json:"generated_at"`
		Nodes        []storage.Summary    `json:"nodes"`
		ActiveEvents []storage.AlertEvent `json:"active_alert_events"`
	}{GeneratedAt: now, Nodes: summaries, ActiveEvents: activeEvents})
}

type historyRange struct {
	Name       string
	Duration   time.Duration
	Resolution time.Duration
}

var historyRanges = map[string]historyRange{
	"1h":  {Name: "1h", Duration: time.Hour, Resolution: time.Minute},
	"6h":  {Name: "6h", Duration: 6 * time.Hour, Resolution: time.Minute},
	"24h": {Name: "24h", Duration: 24 * time.Hour, Resolution: 2 * time.Minute},
	"7d":  {Name: "7d", Duration: 7 * 24 * time.Hour, Resolution: 15 * time.Minute},
	"30d": {Name: "30d", Duration: 30 * 24 * time.Hour, Resolution: time.Hour},
}

func (handler *Handler) serveNode(response http.ResponseWriter, request *http.Request) {
	nodeID := strings.TrimPrefix(request.URL.Path, "/api/ui/v1/nodes/")
	if !protocol.ValidIdentifier(nodeID) {
		writeAPIError(response, "invalid node id", http.StatusBadRequest)
		return
	}
	rangeSpec, ok := historyRanges[request.URL.Query().Get("range")]
	if !ok {
		writeAPIError(response, "range must be one of 1h, 6h, 24h, 7d, 30d", http.StatusBadRequest)
		return
	}
	now := handler.currentTime()
	summary, err := handler.store.NodeSummary(request.Context(), nodeID, now)
	if errors.Is(err, storage.ErrNodeNotFound) {
		writeAPIError(response, "node not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeAPIError(response, "node unavailable", http.StatusServiceUnavailable)
		return
	}
	var targetID string
	var history []storage.HistoryPoint
	var route *storage.RouteSummary
	if len(summary.KnownTargets) > 0 {
		targetID = summary.KnownTargets[0]
		if selected := request.URL.Query().Get("target"); selected != "" {
			found := false
			for _, target := range summary.KnownTargets {
				if target == selected {
					found = true
					targetID = selected
				}
			}
			if !found {
				writeAPIError(response, "target not found for node", http.StatusNotFound)
				return
			}
		}
		history, err = handler.store.History(request.Context(), nodeID, targetID, now.Add(-rangeSpec.Duration), now, rangeSpec.Resolution)
		if err == nil {
			route, err = handler.store.LatestRoute(request.Context(), nodeID, targetID)
		}
		if err != nil {
			writeAPIError(response, "history unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if history == nil {
		history = []storage.HistoryPoint{}
	}
	if targetID == "" && request.URL.Query().Get("target") != "" {
		writeAPIError(response, "target not found for node", http.StatusNotFound)
		return
	}
	info := make(map[string]ipinfo.Info)
	egress, err := handler.store.LatestEgress(request.Context(), nodeID)
	if err != nil {
		writeAPIError(response, "egress unavailable", http.StatusServiceUnavailable)
		return
	}
	var egressInfo *ipinfo.Info
	if egress != nil && egress.Status == "ready" {
		lookup := ipinfo.Info{Status: "disabled"}
		if handler.IPInfo != nil {
			lookup = handler.IPInfo.Lookup(egress.IP)
		}
		egressInfo = &lookup
	}
	if route != nil {
		for _, hop := range route.Hops {
			if hop.Address == "" {
				continue
			}
			if handler.IPInfo != nil {
				info[hop.Address] = handler.IPInfo.Lookup(hop.Address)
			} else {
				info[hop.Address] = ipinfo.Info{Status: "disabled"}
			}
		}
	}
	writeJSON(response, request, http.StatusOK, struct {
		GeneratedAt       time.Time                   `json:"generated_at"`
		Range             string                      `json:"range"`
		ResolutionSeconds int64                       `json:"resolution_seconds"`
		Node              storage.Summary             `json:"node"`
		PrimaryTargetID   string                      `json:"primary_target_id"`
		History           []storage.HistoryPoint      `json:"history"`
		Route             *storage.RouteSummary       `json:"route"`
		IPInfo            map[string]ipinfo.Info      `json:"ip_info"`
		Egress            *protocol.EgressObservation `json:"egress"`
		EgressInfo        *ipinfo.Info                `json:"egress_info"`
	}{now, rangeSpec.Name, int64(rangeSpec.Resolution / time.Second), summary, targetID, history, route, info, egress, egressInfo})
}

type comparePoint struct {
	At        time.Time `json:"at"`
	Value     *float64  `json:"value"`
	GapBefore bool      `json:"gap_before"`
	Sent      *int      `json:"sent"`
	Received  int       `json:"received"`
}

type compareSeries struct {
	NodeID          string         `json:"node_id"`
	DisplayName     string         `json:"display_name"`
	RegionLabel     string         `json:"region_label"`
	TargetID        string         `json:"target_id"`
	TargetAvailable bool           `json:"target_available"`
	Online          bool           `json:"online"`
	Points          []comparePoint `json:"points"`
}

func (handler *Handler) serveCompare(response http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	targetID := query.Get("target")
	if !protocol.ValidIdentifier(targetID) {
		writeAPIError(response, "a valid target id is required", http.StatusBadRequest)
		return
	}
	metric := query.Get("metric")
	if metric != "latency" && metric != "p95" && metric != "jitter" && metric != "loss" {
		writeAPIError(response, "metric must be one of latency, p95, jitter, loss", http.StatusBadRequest)
		return
	}
	rangeName := query.Get("range")
	if rangeName == "" {
		rangeName = "1h"
	}
	if rangeName != "1h" && rangeName != "24h" {
		writeAPIError(response, "compare range must be 1h or 24h", http.StatusBadRequest)
		return
	}
	nodeIDs := query["node"]
	if len(nodeIDs) > capacity.MaxRecords {
		writeAPIError(response, "too many comparison nodes", http.StatusBadRequest)
		return
	}
	selected := make(map[string]bool, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		if !protocol.ValidIdentifier(nodeID) {
			writeAPIError(response, "invalid comparison node id", http.StatusBadRequest)
			return
		}
		selected[nodeID] = true
	}
	now := handler.currentTime()
	end := now.Truncate(time.Minute)
	start := end.Add(-historyRanges[rangeName].Duration)
	ctx := request.Context()
	summaries, err := handler.store.NodesForTarget(ctx, targetID, now)
	if err != nil {
		writeAPIError(response, "comparison unavailable", http.StatusServiceUnavailable)
		return
	}
	series := make([]compareSeries, 0, len(summaries))
	for _, summary := range summaries {
		if len(selected) > 0 && !selected[summary.NodeID] {
			continue
		}
		item := compareSeries{NodeID: summary.NodeID, DisplayName: summary.DisplayName, RegionLabel: summary.RegionLabel, TargetID: targetID, Online: summary.Online, Points: []comparePoint{}}
		for _, known := range summary.KnownTargets {
			if known == targetID {
				item.TargetAvailable = true
				break
			}
		}
		if item.TargetAvailable {
			points, historyErr := handler.store.History(ctx, summary.NodeID, targetID, start, end, time.Minute)
			if historyErr != nil {
				writeAPIError(response, "comparison unavailable", http.StatusServiceUnavailable)
				return
			}
			if len(points) > 0 {
				counts, countErr := handler.store.CompareProbeCounts(ctx, summary.NodeID, targetID, start, end)
				if countErr != nil {
					writeAPIError(response, "comparison unavailable", http.StatusServiceUnavailable)
					return
				}
				for _, point := range points {
					entry := comparePoint{At: point.BucketAt, GapBefore: point.GapBefore, Received: point.Successful}
					count, ok := counts[point.BucketAt]
					// Raw samples may have expired, or a late sample may still await rollup.
					if ok && count.Samples == point.Planned && count.Received == point.Successful {
						entry.Sent = &count.Sent
					}
					entry.Value = compareMetricValue(point, entry.Sent, metric)
					item.Points = append(item.Points, entry)
				}
			}
		}
		series = append(series, item)
	}
	writeJSON(response, request, http.StatusOK, struct {
		GeneratedAt       time.Time       `json:"generated_at"`
		Metric            string          `json:"metric"`
		Range             string          `json:"range"`
		StartAt           time.Time       `json:"start_at"`
		EndAt             time.Time       `json:"end_at"`
		ResolutionSeconds int64           `json:"resolution_seconds"`
		Series            []compareSeries `json:"series"`
	}{now, metric, rangeName, start, end, 60, series})
}

func compareMetricValue(point storage.HistoryPoint, sent *int, metric string) *float64 {
	switch metric {
	case "latency":
		return point.CurrentRTTMS
	case "p95":
		return point.P95MS
	case "jitter":
		return point.JitterMS
	case "loss":
		if sent != nil && *sent > 0 {
			value := float64(*sent-point.Successful) / float64(*sent) * 100
			return &value
		}
	}
	return nil
}

func (handler *Handler) currentTime() time.Time {
	if handler.now != nil {
		return handler.now().UTC()
	}
	return time.Now().UTC()
}

func writeJSON(response http.ResponseWriter, request *http.Request, status int, payload any) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(status)
	if request.Method != http.MethodHead {
		_ = json.NewEncoder(response).Encode(payload)
	}
}

func writeAPIError(response http.ResponseWriter, message string, status int) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(map[string]string{"error": message})
}

func serveAsset(response http.ResponseWriter, request *http.Request, contentType, content string) {
	response.Header().Set("Content-Type", contentType)
	response.Header().Set("Cache-Control", "no-store")
	if request.Method == http.MethodHead {
		return
	}
	_, _ = response.Write([]byte(content))
}

func setSecurityHeaders(response http.ResponseWriter) {
	response.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; img-src 'self'; style-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	response.Header().Set("Referrer-Policy", "no-referrer")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.Header().Set("X-Frame-Options", "DENY")
}
