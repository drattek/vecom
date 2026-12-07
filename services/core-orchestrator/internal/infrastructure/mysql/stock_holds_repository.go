package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

// Lecturas y marcas del stock apartado por ventas sin entregar (ADR 0014).

const mysqlErrBadField = 1054

// ErrStockHoldsSchemaMissing: falta ejecutar 2026-12-07_stock_holds.sql.
var ErrStockHoldsSchemaMissing = errors.New("falta ejecutar el script 2026-12-07_stock_holds.sql en la base de datos")

func isMissingColumn(err error) bool {
	var mysqlErr *mysqlDriver.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlErrBadField
}

// markStockDates anota cuándo se vio por primera vez la entrega o el "no
// entregado". En Odoo "shipped" cuenta como entregado. Sin las columnas no hace
// nada, para no detener la importación de ventas antes de ejecutar el script.
func (r *SalesRepository) markStockDates(ctx context.Context, saleID int64, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE ecom_sales s
		JOIN ecom_channel_connections cc ON cc.id = s.connection_id
		JOIN ecom_channels c ON c.id = cc.channel_id
		SET s.delivered_detected_at = CASE
		        WHEN s.shipping_status = 'delivered' OR (UPPER(c.code) = 'ODOO' AND s.shipping_status = 'shipped')
		        THEN COALESCE(s.delivered_detected_at, ?)
		        ELSE NULL
		    END,
		    s.not_delivered_detected_at = CASE
		        WHEN s.shipping_status = 'not_delivered' THEN COALESCE(s.not_delivered_detected_at, ?)
		        ELSE s.not_delivered_detected_at
		    END
		WHERE s.id = ?`,
		now, now, saleID,
	)
	if err != nil && !isMissingColumn(err) {
		return fmt.Errorf("error marking stock dates of sale %d: %w", saleID, err)
	}
	return nil
}

// RecordStockApplied guarda cuándo empezó a leer la última sincronización de
// stock que ya quedó escrita en MySQL. Sin la columna no hace nada.
func (r *ErpSyncStateRepository) RecordStockApplied(ctx context.Context, feedCode string, startedAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ecom_erp_sync_state (feed_code, last_applied_started_at)
		VALUES (?, ?)
		ON DUPLICATE KEY UPDATE
			last_applied_started_at = GREATEST(COALESCE(last_applied_started_at, VALUES(last_applied_started_at)), VALUES(last_applied_started_at)),
			deleted_at = NULL
	`, feedCode, startedAt)
	if err != nil && !isMissingColumn(err) {
		return fmt.Errorf("recording applied stock sync %s: %w", feedCode, err)
	}
	return nil
}

// StockHoldCandidate es una línea de venta que podría estar apartando stock; la
// decisión la toma application/stock_holds.
type StockHoldCandidate struct {
	SaleID         int64
	ConnectionID   int64
	ConnectionName string
	ChannelCode    string
	ChannelName    string
	ExternalID     string
	OrderNumber    *string
	OrderedAt      time.Time
	OrderStatus    string
	PaymentStatus  string
	ShippingStatus string
	ExternalStatus string
	Fulfillment    bool

	DeliveredDetectedAt    *time.Time
	NotDeliveredDetectedAt *time.Time
	LastSyncedAt           time.Time

	// ProductID es nil cuando la línea no se pudo vincular al catálogo.
	ProductID   *int64
	ProductSKU  *string
	ProductName *string
	SourceCode  string
	ItemSKU     *string
	ItemTitle   *string
	Quantity    float64
	// ProductStock es la existencia total del producto.
	ProductStock int64
}

type StockHoldsRepository struct {
	db Querier
}

func NewStockHoldsRepository(db Querier) *StockHoldsRepository {
	return &StockHoldsRepository{db: db}
}

// AppliedStockSyncs devuelve, por flujo, cuándo empezó a leer la última
// sincronización de stock aplicada.
func (r *StockHoldsRepository) AppliedStockSyncs(ctx context.Context) (map[string]time.Time, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT feed_code, last_applied_started_at FROM ecom_erp_sync_state
		WHERE deleted_at IS NULL AND last_applied_started_at IS NOT NULL`)
	if isMissingColumn(err) {
		return nil, ErrStockHoldsSchemaMissing
	}
	if err != nil {
		return nil, fmt.Errorf("error listing applied stock syncs: %w", err)
	}
	defer rows.Close()

	result := map[string]time.Time{}
	for rows.Next() {
		var feed string
		var startedAt time.Time
		if err := rows.Scan(&feed, &startedAt); err != nil {
			return nil, fmt.Errorf("error reading applied stock sync: %w", err)
		}
		result[feed] = startedAt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating applied stock syncs: %w", err)
	}
	return result, nil
}

// ListCandidates devuelve las líneas que podrían apartar stock. productID 0 =
// todos los productos. releasedBefore descarta las entregas que ya cubrió la
// sincronización de stock de todas las fuentes (cero = no descartar).
func (r *StockHoldsRepository) ListCandidates(ctx context.Context, productID int64, releasedBefore time.Time) ([]StockHoldCandidate, error) {
	query := `
		SELECT s.id, s.connection_id, cc.name, c.code, c.name, s.external_id, s.order_number, s.ordered_at,
		       s.order_status, s.payment_status, s.shipping_status, COALESCE(s.external_status, ''),
		       EXISTS (SELECT 1 FROM ecom_sale_shipments sh
		               WHERE sh.sale_id = s.id AND sh.deleted_at IS NULL AND sh.logistic_type = 'fulfillment'),
		       s.delivered_detected_at, s.not_delivered_detected_at, s.last_synced_at,
		       i.product_id, p.sku, p.name, COALESCE(src.code, ''), i.sku, i.title, i.quantity,
		       CAST(COALESCE((SELECT SUM(ps.available_qty) FROM ecom_product_stock ps
		                      WHERE ps.product_id = i.product_id), 0) AS SIGNED)
		FROM ecom_sale_items i
		JOIN ecom_sales s ON s.id = i.sale_id
		JOIN ecom_channel_connections cc ON cc.id = s.connection_id
		JOIN ecom_channels c ON c.id = cc.channel_id
		LEFT JOIN ecom_products p ON p.id = i.product_id
		LEFT JOIN ecom_sources src ON src.id = p.source_id
		WHERE i.deleted_at IS NULL AND s.deleted_at IS NULL AND i.quantity > 0
		  AND NOT (s.order_status = 'cancelled' AND s.not_delivered_detected_at IS NULL
		           AND s.shipping_status NOT IN ('shipped', 'delivered', 'not_delivered'))`
	args := []any{}
	if !releasedBefore.IsZero() {
		query += `
		  AND NOT (s.delivered_detected_at IS NOT NULL AND s.delivered_detected_at < ?)`
		args = append(args, releasedBefore)
	}
	if productID > 0 {
		query += ` AND i.product_id = ?`
		args = append(args, productID)
	}
	query += ` ORDER BY s.ordered_at ASC, s.id ASC, i.id ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if isMissingColumn(err) {
		return nil, ErrStockHoldsSchemaMissing
	}
	if err != nil {
		return nil, fmt.Errorf("error querying stock hold candidates: %w", err)
	}
	defer rows.Close()

	candidates := make([]StockHoldCandidate, 0)
	for rows.Next() {
		var c StockHoldCandidate
		var delivered, notDelivered sql.NullTime
		if err := rows.Scan(
			&c.SaleID, &c.ConnectionID, &c.ConnectionName, &c.ChannelCode, &c.ChannelName, &c.ExternalID, &c.OrderNumber, &c.OrderedAt,
			&c.OrderStatus, &c.PaymentStatus, &c.ShippingStatus, &c.ExternalStatus,
			&c.Fulfillment,
			&delivered, &notDelivered, &c.LastSyncedAt,
			&c.ProductID, &c.ProductSKU, &c.ProductName, &c.SourceCode, &c.ItemSKU, &c.ItemTitle, &c.Quantity,
			&c.ProductStock,
		); err != nil {
			return nil, fmt.Errorf("error scanning stock hold candidate: %w", err)
		}
		if delivered.Valid {
			c.DeliveredDetectedAt = &delivered.Time
		}
		if notDelivered.Valid {
			c.NotDeliveredDetectedAt = &notDelivered.Time
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating stock hold candidates: %w", err)
	}
	return candidates, nil
}
