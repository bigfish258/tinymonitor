package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"tinyprobe/internal/protocol"
)

func (store *Store) LatestEgress(ctx context.Context, nodeID string) (*protocol.EgressObservation, error) {
	var payload []byte
	err := store.database.QueryRowContext(ctx, `SELECT observation_json FROM node_egress WHERE node_id=?`, nodeID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var observation protocol.EgressObservation
	if err := json.Unmarshal(payload, &observation); err != nil {
		return nil, err
	}
	return &observation, observation.Validate()
}
