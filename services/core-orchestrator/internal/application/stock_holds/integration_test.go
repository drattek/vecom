package stockholds

// Prueba contra un MySQL real DESECHABLE (se omite sin la variable). Requiere
// una base cargada con eco-architecture.sql, 2026-11-25_sales_sync.sql,
// 2026-11-25_telegram_notifications.sql y 2026-12-07_stock_holds.sql; inserta
// datos y vacía las tablas ecom_sale*. Nunca apuntarla a una base real.
//
//	STOCK_HOLDS_TEST_MYSQL_DSN='root:pw@tcp(127.0.0.1:33399)/ecommerce?parseTime=true&loc=Local' \
//	  go test ./internal/application/stock_holds/ -run Integration -v

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

func TestIntegrationStockHolds(t *testing.T) {
	dsn := os.Getenv("STOCK_HOLDS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("STOCK_HOLDS_TEST_MYSQL_DSN no está definido")
	}
	ctx := context.Background()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	exec := func(query string, args ...any) int64 {
		t.Helper()
		result, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		id, _ := result.LastInsertId()
		return id
	}

	for _, table := range []string{"ecom_sale_items", "ecom_sale_charges", "ecom_sale_payments", "ecom_sale_shipments", "ecom_sales"} {
		exec("DELETE FROM " + table)
	}
	exec("UPDATE ecom_erp_sync_state SET last_applied_started_at = NULL")

	suffix := time.Now().Format("150405.000000")
	user := exec("INSERT INTO ecom_api_user (username, password_hash) VALUES (?, 'x')", "h"+suffix)
	currency := exec("INSERT INTO ecom_currencies (name, code, symbol, created_by) VALUES ('Peso', ?, '$', ?)", "H"+suffix, user)
	connectionFor := func(code string) int64 {
		var channel int64
		if err := db.QueryRowContext(ctx, "SELECT id FROM ecom_channels WHERE code = ?", code).Scan(&channel); err != nil {
			channel = exec("INSERT INTO ecom_channels (name, code, created_by) VALUES (?, ?, ?)", code, code, user)
		}
		return exec("INSERT INTO ecom_channel_connections (channel_id, name, status, currency_id, created_by) VALUES (?, ?, 'active', ?, ?)", channel, code+suffix, currency, user)
	}
	mercadoLibre, odoo := connectionFor(channelMercadoLibre), connectionFor(channelOdoo)

	var source int64
	if err := db.QueryRowContext(ctx, "SELECT id FROM ecom_sources WHERE code = 'DYNAMICS' LIMIT 1").Scan(&source); err != nil {
		source = exec("INSERT INTO ecom_sources (code, name, created_by) VALUES ('DYNAMICS', 'Dynamics', ?)", user)
	}
	product := exec("INSERT INTO ecom_products (sku, part_number, name, status, source_id, created_by) VALUES (?, 'P1', 'Pieza', 'active', ?, ?)", "H"+suffix, source, user)
	branch := exec("INSERT INTO ecom_branches (name, created_by) VALUES (?, ?)", "S"+suffix, user)
	warehouse := exec("INSERT INTO ecom_warehouses (branch_id, name, created_by) VALUES (?, ?, ?)", branch, "A"+suffix, user)
	exec("INSERT INTO ecom_product_stock (product_id, branch_id, warehouse_id, available_qty) VALUES (?, ?, ?, 10)", product, branch, warehouse)

	sales := mysqlInfra.NewSalesRepository(db)
	now := time.Now().Truncate(time.Second)
	save := func(connection int64, externalID, shipping string, productID *int64, quantity float64, at time.Time, logistic string) {
		t.Helper()
		paid, title := "paid", "Pieza vendida"
		record := mysqlInfra.SaleRecord{
			ConnectionID: connection, ExternalID: externalID, OrderStatus: "confirmed",
			PaymentStatus: &paid, ShippingStatus: &shipping, OrderedAt: now.Add(-48 * time.Hour),
			Items: []mysqlInfra.SaleItemRecord{{ExternalID: "l1", Title: &title, Quantity: quantity, ProductID: productID}},
		}
		if logistic != "" {
			record.Shipments = []mysqlInfra.SaleShipmentRecord{{ExternalID: "s1", LogisticType: &logistic}}
		}
		if err := mysqlInfra.WithinTx(ctx, db, func(tx *sql.Tx) error {
			_, err := mysqlInfra.NewSalesRepository(tx).Save(ctx, record, nil, at)
			return err
		}); err != nil {
			t.Fatalf("saving %s: %v", externalID, err)
		}
	}
	mark := func(externalID, column string) *time.Time {
		t.Helper()
		var value sql.NullTime
		if err := db.QueryRowContext(ctx, "SELECT "+column+" FROM ecom_sales WHERE external_id = ?", externalID).Scan(&value); err != nil {
			t.Fatal(err)
		}
		if !value.Valid {
			return nil
		}
		return &value.Time
	}

	detected := now.Add(-2 * time.Hour)
	save(mercadoLibre, "to-ship", "ready_to_ship", &product, 2, detected, "")
	save(mercadoLibre, "full", "ready_to_ship", &product, 5, detected, "fulfillment")
	save(mercadoLibre, "delivered", "delivered", &product, 1, detected, "")
	save(odoo, "odoo-delivered", "shipped", &product, 1, detected, "")
	save(mercadoLibre, "in-transit", "shipped", &product, 1, detected, "")
	save(mercadoLibre, "returned", "not_delivered", &product, 1, detected, "")
	save(mercadoLibre, "unlinked", "pending", nil, 3, detected, "")

	// Una segunda lectura no mueve la primera detección.
	save(mercadoLibre, "delivered", "delivered", &product, 1, now, "")
	if got := mark("delivered", "delivered_detected_at"); got == nil || !got.Equal(detected) {
		t.Errorf("delivered_detected_at = %v, se esperaba %v", got, detected)
	}
	if mark("odoo-delivered", "delivered_detected_at") == nil {
		t.Error("el enviado de Odoo no quedó como entregado")
	}
	if mark("in-transit", "delivered_detected_at") != nil {
		t.Error("el enviado de MercadoLibre quedó como entregado")
	}
	if mark("returned", "not_delivered_detected_at") == nil {
		t.Error("falta not_delivered_detected_at")
	}

	service := NewService(mysqlInfra.NewStockHoldsRepository(db))
	reserved := func(want int64) {
		t.Helper()
		holds, err := service.ForProduct(ctx, product)
		if err != nil {
			t.Fatal(err)
		}
		if holds.Reserved != want {
			t.Errorf("apartado = %d, se esperaba %d (%d líneas)", holds.Reserved, want, len(holds.Lines))
		}
	}

	// Sin sincronización de stock aplicada: todo menos Full.
	reserved(2 + 1 + 1 + 1 + 1)

	states := mysqlInfra.NewErpSyncStateRepository(db)
	apply := func(feed string, at time.Time) {
		t.Helper()
		if err := states.RecordStockApplied(ctx, feed, at); err != nil {
			t.Fatal(err)
		}
	}
	// Una lectura que empezó antes de detectar la entrega no libera.
	apply(domain.ErpFeedStock, detected.Add(-time.Hour))
	reserved(6)
	apply(domain.ErpFeedStock, now)
	reserved(4)
	// La marca nunca retrocede.
	apply(domain.ErpFeedStock, detected.Add(-time.Hour))
	reserved(4)
	// Con ambos flujos aplicados se activa el descarte en la consulta.
	apply(domain.ErpFeedNissanStock, now)
	reserved(4)

	report, err := service.Report(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Products) != 1 || len(report.Unlinked) != 1 {
		t.Fatalf("productos = %d, sin vincular = %d", len(report.Products), len(report.Unlinked))
	}
	if p := report.Products[0]; p.Stock != 10 || p.Reserved != 4 || p.Available != 6 || p.SKU != "H"+suffix {
		t.Errorf("resumen = %+v", p)
	}

	if _, err := sales.FindOpenExternalIDs(ctx, mercadoLibre, now.AddDate(0, 0, -90)); err != nil {
		t.Errorf("ventas abiertas: %v", err)
	}
}
