package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

// ErrSaleSyncSettingsTableMissing indica que falta ejecutar
// 2026-11-28_sales_sync_settings.sql.
var ErrSaleSyncSettingsTableMissing = errors.New("table ecom_sale_sync_settings does not exist")

const mysqlErrNoSuchTable = 1146

// SaleSyncSettingsDTO es lo que se guardó desde el dashboard.
type SaleSyncSettingsDTO struct {
	IsEnabled       bool
	IntervalMinutes int
}

type SaleSyncSettingsRepository struct {
	db Querier
	// table es una constante del código, nunca una entrada externa.
	table string
}

func NewSaleSyncSettingsRepository(db Querier) *SaleSyncSettingsRepository {
	return &SaleSyncSettingsRepository{db: db, table: "ecom_sale_sync_settings"}
}

// NewQuestionSyncSettingsRepository guarda la configuración del job de
// preguntas (ADR 0013), en una tabla con las mismas columnas.
func NewQuestionSyncSettingsRepository(db Querier) *SaleSyncSettingsRepository {
	return &SaleSyncSettingsRepository{db: db, table: "ecom_question_sync_settings"}
}

func isMissingTable(err error) bool {
	var mysqlErr *mysqlDriver.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlErrNoSuchTable
}

// Find devuelve (nil, nil) si no se ha guardado nada, también cuando la tabla
// aún no existe: así desplegar antes de ejecutar el SQL no cambia nada.
func (r *SaleSyncSettingsRepository) Find(ctx context.Context) (*SaleSyncSettingsDTO, error) {
	var dto SaleSyncSettingsDTO
	err := r.db.QueryRowContext(ctx, `
		SELECT is_enabled, interval_minutes
		FROM `+r.table+`
		WHERE singleton_key = 1 AND deleted_at IS NULL
	`).Scan(&dto.IsEnabled, &dto.IntervalMinutes)
	switch {
	case errors.Is(err, sql.ErrNoRows), isMissingTable(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading %s: %w", r.table, err)
	}
	return &dto, nil
}

func (r *SaleSyncSettingsRepository) Save(ctx context.Context, settings SaleSyncSettingsDTO, actorID int64) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO `+r.table+` (singleton_key, is_enabled, interval_minutes, created_by)
		VALUES (1, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			is_enabled = VALUES(is_enabled),
			interval_minutes = VALUES(interval_minutes),
			updated_by = VALUES(created_by),
			deleted_at = NULL
	`, settings.IsEnabled, settings.IntervalMinutes, actorID)
	if isMissingTable(err) {
		return ErrSaleSyncSettingsTableMissing
	}
	if err != nil {
		return fmt.Errorf("saving %s: %w", r.table, err)
	}
	return nil
}
