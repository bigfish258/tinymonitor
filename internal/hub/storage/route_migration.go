package storage

import "database/sql"

// The only schema change is additive and transactional. Old rows retain unknown metadata.
func migrateSchemaV4(database *sql.DB) error {
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil {
		return err
	}
	if version >= 4 {
		return tx.Commit()
	}
	if _, err := tx.Exec("ALTER TABLE route_snapshots ADD COLUMN metadata_json BLOB NOT NULL DEFAULT '{}'"); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO schema_migrations(version, applied_at) VALUES (4, unixepoch('subsec') * 1000000000)"); err != nil {
		return err
	}
	return tx.Commit()
}
