package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"tinyprobe/internal/hub/capacity"
)

var ErrEnrollmentDenied = errors.New("enrollment denied")
var ErrEnrollmentUnclaimed = fmt.Errorf("%w: installation has never claimed an identity", ErrEnrollmentDenied)
var ErrEnrollmentCapacity = errors.New("enrollment capacity reached")
var ErrNodeRevoked = errors.New("node revoked")

type Invitation struct {
	AgentID   string    `json:"agent_id"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
}
type Registration struct {
	AgentID     string     `json:"agent_id"`
	KeyID       string     `json:"key_id"`
	DisplayName string     `json:"display_name"`
	Secret      string     `json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	Revoked     bool       `json:"revoked"`
	LastSeenAt  *time.Time `json:"last_seen_at"`
}

func migrateSchemaV5(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		return err
	}
	if version >= 5 {
		return tx.Commit()
	}
	for _, statement := range []string{
		`CREATE TABLE enrollment_invites (token_hash TEXT PRIMARY KEY, agent_id TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL, expires_at INTEGER NOT NULL, used_at INTEGER)`,
		`CREATE TABLE registered_agents (agent_id TEXT PRIMARY KEY, key_id TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL, secret TEXT NOT NULL, nonce_hash TEXT NOT NULL, created_at INTEGER NOT NULL, revoked_at INTEGER)`,
		`INSERT INTO schema_migrations(version,applied_at) VALUES(5,unixepoch('subsec')*1000000000)`,
	} {
		if _, err = tx.Exec(statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// The DB now contains HMAC keys. Refuse unsafe state before enabling enrollment.
func CheckPrivateDatabase(path string) error {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
		return errors.New("enrollment requires a private database directory")
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(file)
		if errors.Is(err, os.ErrNotExist) && file != path {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("enrollment requires private database files")
		}
	}
	return nil
}
func digestToken(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
func validEnrollmentSecret(value string) bool {
	_, err := hex.DecodeString(value)
	return err == nil && len(value) == 64 && value == strings.ToLower(value)
}
func randomHex(size int) (string, error) {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *Store) CreateInvitation(ctx context.Context, name string, now time.Time) (Invitation, error) {
	if name == "" || name != strings.TrimSpace(name) || len([]rune(name)) > 64 {
		return Invitation{}, ErrEnrollmentDenied
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return Invitation{}, ErrEnrollmentDenied
		}
	}
	token, err := randomHex(32)
	if err != nil {
		return Invitation{}, err
	}
	id, err := randomHex(16)
	if err != nil {
		return Invitation{}, err
	}
	invite := Invitation{AgentID: "self-" + id, Code: token, ExpiresAt: now.UTC().Add(15 * time.Minute)}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return Invitation{}, err
	}
	defer tx.Rollback()
	// Expired unused codes need no recovery; used codes permit same-client retry for 24h.
	if _, err = tx.ExecContext(ctx, `DELETE FROM enrollment_invites WHERE (used_at IS NULL AND expires_at<=?) OR (used_at IS NOT NULL AND used_at<=?)`, now.UnixNano(), now.Add(-24*time.Hour).UnixNano()); err != nil {
		return Invitation{}, err
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM enrollment_invites`).Scan(&count); err != nil {
		return Invitation{}, err
	}
	if count >= 32 {
		return Invitation{}, ErrEnrollmentCapacity
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO enrollment_invites(token_hash,agent_id,display_name,expires_at) VALUES(?,?,?,?)`, digestToken(token), invite.AgentID, name, invite.ExpiresAt.UnixNano()); err != nil {
		return Invitation{}, err
	}
	return invite, tx.Commit()
}

// RedeemInvitation atomically binds a code to a single installation. The client
// has persisted its secret/nonce before calling; neither is returned in the API.
func (s *Store) RedeemInvitation(ctx context.Context, code, secret, nonce string, staticIDs map[string]bool, maxNodes int, now time.Time) (Registration, error) {
	limit, err := capacity.Resolve(maxNodes)
	if err != nil {
		return Registration{}, err
	}
	if !validEnrollmentSecret(code) || !validEnrollmentSecret(secret) || !validEnrollmentSecret(nonce) {
		return Registration{}, ErrEnrollmentDenied
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return Registration{}, err
	}
	defer tx.Rollback()
	var id, name string
	var expires int64
	var used sql.NullInt64
	// Even after invitation cleanup/revocation, nonce ownership survives. Never
	// advise replacing a code when this installation may already own an identity.
	var bound bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM registered_agents WHERE nonce_hash=? OR secret=?)`, digestToken(nonce), secret).Scan(&bound); err != nil {
		return Registration{}, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT agent_id,display_name,expires_at,used_at FROM enrollment_invites WHERE token_hash=?`, digestToken(code)).Scan(&id, &name, &expires, &used); errors.Is(err, sql.ErrNoRows) {
		if !bound {
			return Registration{}, ErrEnrollmentUnclaimed
		}
		return Registration{}, ErrEnrollmentDenied
	} else if err != nil {
		return Registration{}, err
	}
	if _, reserved := staticIDs[id]; reserved {
		return Registration{}, ErrEnrollmentDenied
	}
	if used.Valid {
		if now.UnixNano() >= used.Int64+int64(24*time.Hour) {
			return Registration{}, ErrEnrollmentDenied
		}
		reg, nonceHash, err := readRegistration(ctx, tx, id)
		if err != nil {
			return Registration{}, err
		}
		if reg.Revoked || subtle.ConstantTimeCompare([]byte(reg.Secret), []byte(secret)) != 1 || subtle.ConstantTimeCompare([]byte(nonceHash), []byte(digestToken(nonce))) != 1 {
			return Registration{}, ErrEnrollmentDenied
		}
		return reg, tx.Commit()
	}
	if bound {
		return Registration{}, ErrEnrollmentDenied
	}
	if now.UnixNano() >= expires {
		return Registration{}, ErrEnrollmentUnclaimed
	}
	var active, total int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN revoked_at IS NULL THEN 1 END) FROM registered_agents`).Scan(&total, &active); err != nil {
		return Registration{}, err
	}
	staticCount := 0
	for _, active := range staticIDs {
		if active {
			staticCount++
		}
	}
	if active+staticCount >= limit || total >= capacity.MaxRecords {
		return Registration{}, ErrEnrollmentCapacity
	}
	reg := Registration{AgentID: id, KeyID: "key-" + id, DisplayName: name, Secret: secret, CreatedAt: now.UTC()}
	if _, err = tx.ExecContext(ctx, `INSERT INTO registered_agents(agent_id,key_id,display_name,secret,nonce_hash,created_at) VALUES(?,?,?,?,?,?)`, id, reg.KeyID, name, secret, digestToken(nonce), now.UnixNano()); err != nil {
		return Registration{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE enrollment_invites SET used_at=? WHERE token_hash=?`, now.UnixNano(), digestToken(code)); err != nil {
		return Registration{}, err
	}
	return reg, tx.Commit()
}

type registrationReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readRegistration(ctx context.Context, reader registrationReader, id string) (Registration, string, error) {
	var reg Registration
	var created int64
	var revoked, lastSeen sql.NullInt64
	var nonceHash string
	err := reader.QueryRowContext(ctx, `SELECT r.agent_id,r.key_id,r.display_name,r.secret,r.nonce_hash,r.created_at,r.revoked_at,n.last_seen_at FROM registered_agents r LEFT JOIN nodes n ON n.id=r.agent_id WHERE r.agent_id=?`, id).Scan(&reg.AgentID, &reg.KeyID, &reg.DisplayName, &reg.Secret, &nonceHash, &created, &revoked, &lastSeen)
	if err != nil {
		return reg, "", err
	}
	reg.CreatedAt = time.Unix(0, created).UTC()
	reg.Revoked = revoked.Valid
	if lastSeen.Valid {
		at := time.Unix(0, lastSeen.Int64).UTC()
		reg.LastSeenAt = &at
	}
	return reg, nonceHash, nil
}
func (s *Store) Registration(ctx context.Context, id string) (Registration, error) {
	reg, _, err := readRegistration(ctx, s.database, id)
	return reg, err
}
func (s *Store) Registrations(ctx context.Context) ([]Registration, error) {
	rows, err := s.database.QueryContext(ctx, `SELECT agent_id FROM registered_agents ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	result := []Registration{}
	for _, id := range ids {
		reg, err := s.Registration(ctx, id)
		if err != nil {
			return nil, err
		}
		reg.Secret = ""
		result = append(result, reg)
	}
	return result, nil
}
func (s *Store) RevokeRegistration(ctx context.Context, id string, now time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	result, err := s.database.ExecContext(ctx, `UPDATE registered_agents SET revoked_at=COALESCE(revoked_at,?),secret='' WHERE agent_id=?`, now.UnixNano(), id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrEnrollmentDenied
	}
	return nil
}
