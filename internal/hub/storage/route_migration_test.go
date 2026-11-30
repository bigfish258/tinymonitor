package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinyprobe/internal/protocol"
)

func routeBatch(routes []protocol.RouteSnapshot) protocol.Batch {
	return protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "node", BatchID: "route-test", GeneratedAt: routes[len(routes)-1].ObservedAt, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), Routes: routes}
}

func TestPrunePreservesLatestOneTimeRoute(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "routes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	old := now.Add(-45 * 24 * time.Hour)
	batch := routeBatch([]protocol.RouteSnapshot{{TargetID: "target", ObservedAt: old, Visibility: "unobservable"}, {TargetID: "target", ObservedAt: old.Add(time.Hour), Visibility: "unobservable"}})
	if _, err := s.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
		t.Fatal(err)
	}
	result, err := s.Prune(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	if result.RouteSnapshots != 1 {
		t.Fatalf("pruned %d routes; expected only superseded snapshot", result.RouteSnapshots)
	}
	latest, err := s.LatestRoute(context.Background(), "node", "target")
	if err != nil || latest == nil || !latest.ObservedAt.Equal(old.Add(time.Hour)) {
		t.Fatalf("latest static route lost: %+v %v", latest, err)
	}
}

func TestSchema3MigrationPreservesOldRoutesAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	batch := routeBatch([]protocol.RouteSnapshot{{TargetID: "target", ObservedAt: now, Visibility: "visible", Hops: []protocol.RouteHop{{Number: 1, Address: "1.1.1.1"}}}})
	if _, err = s.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	// Recreate the exact v3 route table shape, keeping existing data.
	if _, err = s.database.Exec(`ALTER TABLE route_snapshots DROP COLUMN metadata_json`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.database.Exec(`DELETE FROM schema_migrations WHERE version>=4; DROP TABLE enrollment_invites; DROP TABLE registered_agents`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		route, err := s.LatestRoute(context.Background(), "node", "target")
		if err != nil {
			t.Fatal(err)
		}
		if route.Method != "" || route.Reached != nil || len(route.Hops) != 1 || route.Hops[0].RTTMS != nil || route.Hops[0].Address != "1.1.1.1" {
			t.Fatalf("legacy data altered: %+v", route)
		}
		s.Close()
	}
	if version, err := Inspect(path); err != nil || version != CurrentSchemaVersion {
		t.Fatalf("schema=%d err=%v", version, err)
	}
}

func TestRouteIdentityIgnoresRTTAndResetsAcrossEvidenceBoundaries(t *testing.T) {
	for _, kind := range []string{"rtt", "new path", "old metadata", "destination changed", "visibility changed", "unknown hop retained"} {
		t.Run(kind, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "routes.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			now := time.Now().UTC()
			reached := false
			routes := make([]protocol.RouteSnapshot, 3)
			for i := range routes {
				rtt := float64(i + 1)
				routes[i] = protocol.RouteSnapshot{TargetID: "target", ObservedAt: now.Add(time.Duration(i) * time.Minute), Visibility: "visible", Method: "udp", ResolvedAddress: "1.1.1.1", Reached: &reached, Hops: []protocol.RouteHop{{Number: 1, Address: "8.8.8.8", RTTMS: &rtt}, {Number: 2}}}
			}
			switch kind {
			case "new path":
				routes[0].Hops[0].Address = "9.9.9.9"
			case "old metadata":
				routes[0].Method = ""
				routes[0].ResolvedAddress = ""
				routes[0].Reached = nil
				routes[0].Hops[0].Address = "9.9.9.9"
			case "destination changed":
				routes[0].ResolvedAddress = "1.0.0.1"
				routes[0].Hops[0].Address = "9.9.9.9"
			case "visibility changed":
				routes[0].Hops[1].Address = "9.9.9.9"
			case "unknown hop retained":
				routes[0].Hops = routes[0].Hops[:1]
			}
			batch := routeBatch(routes)
			if _, err := s.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
				t.Fatal(err)
			}
			route, err := s.LatestRoute(context.Background(), "node", "target")
			if err != nil {
				t.Fatal(err)
			}
			if route.ChangeConfirmed != (kind == "new path") {
				t.Fatalf("unexpected route change: %+v", route)
			}
			if route.Method != "udp" || route.ResolvedAddress != "1.1.1.1" || route.Reached == nil || *route.Reached || *route.Hops[0].RTTMS != 3 || len(route.Hops) != 2 {
				t.Fatalf("new metadata lost: %+v", route)
			}
		})
	}
}
