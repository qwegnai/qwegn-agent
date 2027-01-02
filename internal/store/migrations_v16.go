package store

import (
	"context"
	"database/sql"
	"fmt"
)

func applySchemaV16Tx(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'automations'",
	).Scan(&tableCount); err != nil {
		return fmt.Errorf("store: inspect automations before v16 migration: %w", err)
	}
	if tableCount == 0 {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 16"); err != nil {
			return fmt.Errorf("store: set user_version: %w", err)
		}
		return nil
	}
	hasCol, err := columnExists(ctx, tx, "automations", "graph_spec_json")
	if err != nil {
		return err
	}
	if !hasCol {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE automations ADD COLUMN graph_spec_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("store: apply v16 schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 16"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}
