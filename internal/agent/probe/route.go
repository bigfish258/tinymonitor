package probe

import (
	"bufio"
	"errors"
	"math"
	"net"
	"strconv"
	"strings"
)

type RouteVisibility string

const (
	RouteVisible      RouteVisibility = "visible"
	RouteUnobservable RouteVisibility = "unobservable"
	RouteUnavailable  RouteVisibility = "unavailable"
)

type RouteHop struct {
	Number  int      `json:"number"`
	Address string   `json:"address"`
	RTTMS   *float64 `json:"rtt_ms,omitempty"`
}

type Route struct {
	Visibility  RouteVisibility `json:"visibility"`
	FailureKind string          `json:"failure_kind,omitempty"`
	Hops        []RouteHop      `json:"hops"`
}

func ParseRoute(output string) (Route, error) {
	if strings.TrimSpace(output) == "" {
		return Route{}, errors.New("route output is empty")
	}

	route := Route{Visibility: RouteUnobservable}
	sawHopLine := false
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		hopNumber, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		if hopNumber <= 0 || hopNumber > 64 {
			continue
		}
		if len(route.Hops) > 0 && hopNumber <= route.Hops[len(route.Hops)-1].Number {
			return Route{}, errors.New("route hop numbers are not increasing")
		}
		sawHopLine = true
		hop := RouteHop{Number: hopNumber}
		for index, field := range fields[1:] {
			candidate := strings.Trim(field, "()")
			if net.ParseIP(candidate) == nil {
				continue
			}
			route.Visibility = RouteVisible
			hop.Address = net.ParseIP(candidate).String()
			// -q 1 emits one measurement. Never infer RTT for a nonresponding hop.
			if index+3 < len(fields) && fields[index+3] == "ms" {
				if rtt, err := strconv.ParseFloat(fields[index+2], 64); err == nil && rtt >= 0 && rtt <= 120000 && !math.IsNaN(rtt) && !math.IsInf(rtt, 0) {
					hop.RTTMS = &rtt
				}
			}
			break
		}
		route.Hops = append(route.Hops, hop)
	}
	if err := scanner.Err(); err != nil {
		return Route{}, err
	}
	if !sawHopLine {
		return Route{}, errors.New("route output contains no hop lines")
	}
	return route, nil
}
