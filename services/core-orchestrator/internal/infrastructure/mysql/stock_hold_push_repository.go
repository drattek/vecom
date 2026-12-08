package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Activación y control del envío del stock disponible (ADR 0014).

// ErrStockHoldPushSchemaMissing: falta ejecutar 2026-12-07_stock_holds_push.sql.
var ErrStockHoldPushSchemaMissing = errors.New("falta ejecutar el script 2026-12-07_stock_holds_push.sql en la base de datos")

// StockHoldPush es el estado de envío de un producto. Las firmas resumen lo
// apartado; "0" = nada.
type StockHoldPush struct {
	ProductID       int64
	TargetSignature string
	PushedSignature string
	Attempts        int
	NextAttemptAt   *time.Time
	LastError       *string
}

type StockHoldPushRepository struct {
	db Querier
}

func NewStockHoldPushRepository(db Querier) *StockHoldPushRepository {
	return &StockHoldPushRepository{db: db}
}

// IsEnabled: sin tabla o sin fila el envío está apagado.
func (r *StockHoldPushRepository) IsEnabled(ctx context.Context) (bool, error) {
	var enabled bool
	err := r.db.QueryRowContext(ctx,
		`SELECT is_enabled FROM ecom_stock_hold_settings WHERE id = 1 AND deleted_at IS NULL`,
	).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) || isMissingTable(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("error reading stock hold settings: %w", err)
	}
	return enabled, nil
}

func (r *StockHoldPushRepository) SetEnabled(ctx context.Context, enabled bool, actorID int64) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ecom_stock_hold_settings (id, is_enabled, created_by, updated_by)
		VALUES (1, ?, ?, ?)
		ON DUPLICATE KEY UPDATE is_enabled = VALUES(is_enabled), updated_by = VALUES(updated_by), deleted_at = NULL`,
		enabled, actorID, actorID)
	if isMissingTable(err) {
		return ErrStockHoldPushSchemaMissing
	}
	if err != nil {
		return fmt.Errorf("error saving stock hold settings: %w", err)
	}
	return nil
}

// List devuelve el estado de envío de todos los productos que alguna vez
// tuvieron algo apartado. Sin tabla devuelve ErrStockHoldPushSchemaMissing.
func (r *StockHoldPushRepository) List(ctx context.Context) ([]StockHoldPush, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT product_id, target_signature, pushed_signature, attempts, next_attempt_at, last_error
		FROM ecom_stock_hold_pushes WHERE deleted_at IS NULL`)
	if isMissingTable(err) {
		return nil, ErrStockHoldPushSchemaMissing
	}
	if err != nil {
		return nil, fmt.Errorf("error listing stock hold pushes: %w", err)
	}
	defer rows.Close()

	pushes := make([]StockHoldPush, 0)
	for rows.Next() {
		var p StockHoldPush
		var next sql.NullTime
		if err := rows.Scan(&p.ProductID, &p.TargetSignature, &p.PushedSignature, &p.Attempts, &next, &p.LastError); err != nil {
			return nil, fmt.Errorf("error reading stock hold push: %w", err)
		}
		if next.Valid {
			p.NextAttemptAt = &next.Time
		}
		pushes = append(pushes, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating stock hold pushes: %w", err)
	}
	return pushes, nil
}

// Save guarda el resultado de un intento.
func (r *StockHoldPushRepository) Save(ctx context.Context, p StockHoldPush, now time.Time) error {
	var lastError *string
	if p.LastError != nil {
		truncated := truncateText(*p.LastError, 1000)
		lastError = &truncated
	}
	var pushedAt *time.Time
	if p.PushedSignature == p.TargetSignature {
		pushedAt = &now
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ecom_stock_hold_pushes
			(product_id, target_signature, pushed_signature, attempts, next_attempt_at, last_error, pushed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			target_signature = VALUES(target_signature),
			pushed_signature = VALUES(pushed_signature),
			attempts = VALUES(attempts),
			next_attempt_at = VALUES(next_attempt_at),
			last_error = VALUES(last_error),
			pushed_at = COALESCE(VALUES(pushed_at), pushed_at),
			deleted_at = NULL`,
		p.ProductID, truncateText(p.TargetSignature, 500), truncateText(p.PushedSignature, 500),
		p.Attempts, p.NextAttemptAt, lastError, pushedAt)
	if err != nil {
		return fmt.Errorf("error saving stock hold push of product %d: %w", p.ProductID, err)
	}
	return nil
}

// truncateText corta a max caracteres sin partir uno.
func truncateText(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

// PublishedConnectionIDs son las conexiones activas donde el producto tiene
// alguna publicación sin cerrar.
func (r *StockHoldPushRepository) PublishedConnectionIDs(ctx context.Context, productID int64) ([]int64, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT m.connection_id
		FROM ecom_channel_product_map m
		JOIN ecom_channel_connections cc ON cc.id = m.connection_id
		WHERE m.product_id = ? AND m.deleted_at IS NULL AND cc.deleted_at IS NULL AND cc.status = 'active'
		  AND m.external_id IS NOT NULL AND m.external_id <> '' AND m.status <> 'closed'
		ORDER BY m.connection_id`, productID)
	if err != nil {
		return nil, fmt.Errorf("error listing published connections of product %d: %w", productID, err)
	}
	defer rows.Close()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("error reading published connection: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating published connections: %w", err)
	}
	return ids, nil
}
