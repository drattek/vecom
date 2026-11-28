package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// NewSaleDTO es una venta recién registrada, sin datos del cliente.
type NewSaleDTO struct {
	ID             int64
	ConnectionName string
	ExternalID     string
	OrderNumber    string
	OrderStatus    string
	PaymentStatus  string
	OrderedAt      time.Time
	CurrencyCode   string
	TotalAmount    *float64
	// RegisteredAt es cuando la sincronización la guardó por primera vez.
	RegisteredAt time.Time
}

type NewSaleItemDTO struct {
	SKU      string
	Title    string
	Quantity float64
}

// NewSales devuelve las ventas no canceladas, hechas en los últimos maxAge y
// guardadas en los últimos registeredWithin. Solo cuentan las posteriores a la
// primera sincronización de su conexión: así la carga inicial del historial no
// se avisa.
func (r *NotificationQueryRepository) NewSales(ctx context.Context, maxAge, registeredWithin time.Duration) ([]NewSaleDTO, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT s.id, cc.name, s.external_id, s.order_number, s.order_status, s.payment_status,
		       s.ordered_at, s.currency_code, s.total_amount, s.created_at
		FROM ecom_sales s
		JOIN ecom_channel_connections cc ON cc.id = s.connection_id
		JOIN ecom_sale_sync_state st ON st.connection_id = s.connection_id
		WHERE s.ordered_at >= NOW() - INTERVAL ? SECOND
		  AND s.created_at >= NOW() - INTERVAL ? SECOND
		  AND s.ordered_at >= st.created_at
		  AND s.order_status <> 'cancelled' AND s.deleted_at IS NULL
		ORDER BY s.ordered_at, s.id
	`, int64(maxAge.Seconds()), int64(registeredWithin.Seconds()))
	if err != nil {
		return nil, fmt.Errorf("listing new sales: %w", err)
	}
	defer rows.Close()

	sales := make([]NewSaleDTO, 0)
	for rows.Next() {
		var (
			sale                  NewSaleDTO
			orderNumber, currency sql.NullString
			total                 sql.NullFloat64
		)
		if err := rows.Scan(&sale.ID, &sale.ConnectionName, &sale.ExternalID, &orderNumber, &sale.OrderStatus,
			&sale.PaymentStatus, &sale.OrderedAt, &currency, &total, &sale.RegisteredAt); err != nil {
			return nil, fmt.Errorf("reading new sale: %w", err)
		}
		sale.OrderNumber = orderNumber.String
		sale.CurrencyCode = currency.String
		if total.Valid {
			sale.TotalAmount = &total.Float64
		}
		sales = append(sales, sale)
	}
	return sales, rows.Err()
}

func (r *NotificationQueryRepository) SaleItems(ctx context.Context, saleID int64) ([]NewSaleItemDTO, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT sku, title, quantity
		FROM ecom_sale_items
		WHERE sale_id = ? AND deleted_at IS NULL
		ORDER BY id
	`, saleID)
	if err != nil {
		return nil, fmt.Errorf("listing items of sale %d: %w", saleID, err)
	}
	defer rows.Close()

	items := make([]NewSaleItemDTO, 0)
	for rows.Next() {
		var (
			item       NewSaleItemDTO
			sku, title sql.NullString
		)
		if err := rows.Scan(&sku, &title, &item.Quantity); err != nil {
			return nil, fmt.Errorf("reading sale item: %w", err)
		}
		item.SKU, item.Title = sku.String, title.String
		items = append(items, item)
	}
	return items, rows.Err()
}
