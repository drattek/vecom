package stockholds

import (
	"context"
	"testing"
	"time"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

var testNow = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func at(daysAgo int) *time.Time {
	t := testNow.AddDate(0, 0, -daysAgo)
	return &t
}

func candidate(change func(*mysqlInfra.StockHoldCandidate)) mysqlInfra.StockHoldCandidate {
	id := int64(1)
	c := mysqlInfra.StockHoldCandidate{
		ChannelCode: "MERCADOLIBRE", OrderStatus: "confirmed", PaymentStatus: "paid",
		ShippingStatus: "ready_to_ship", LastSyncedAt: testNow, ProductID: &id,
		SourceCode: "DYNAMICS", Quantity: 1,
	}
	if change != nil {
		change(&c)
	}
	return c
}

func TestEvaluate(t *testing.T) {
	applied := map[string]time.Time{domain.ErpFeedStock: *at(1), domain.ErpFeedNissanStock: *at(5)}
	type c = mysqlInfra.StockHoldCandidate

	cases := []struct {
		name   string
		change func(*c)
		want   string // "" = no aparta
	}{
		{"listo para enviar", nil, ReasonToShip},
		{"pago pendiente", func(x *c) { x.OrderStatus, x.PaymentStatus = "pending", "pending" }, ReasonPendingPayment},
		{"en camino", func(x *c) { x.ShippingStatus = "shipped" }, ReasonInTransit},
		{"fulfillment", func(x *c) { x.Fulfillment = true }, ""},
		{"borrador de Odoo", func(x *c) { x.ChannelCode, x.ExternalStatus = "ODOO", "draft" }, ""},
		{"cancelada", func(x *c) { x.OrderStatus = "cancelled" }, ""},
		{"envío cancelado", func(x *c) { x.ShippingStatus = "cancelled" }, ""},
		{"reembolsada antes de enviar", func(x *c) { x.PaymentStatus = "refunded" }, ""},
		{"reembolsada ya en camino", func(x *c) { x.PaymentStatus, x.ShippingStatus = "refunded", "shipped" }, ReasonInTransit},
		{"entregada antes de la sincronización", func(x *c) { x.ShippingStatus, x.DeliveredDetectedAt = "delivered", at(3) }, ""},
		{"entregada después de la sincronización", func(x *c) { x.ShippingStatus, x.DeliveredDetectedAt = "delivered", at(0) }, ReasonAwaitingStockSync},
		{"cada fuente usa su flujo", func(x *c) {
			x.ShippingStatus, x.DeliveredDetectedAt, x.SourceCode = "delivered", at(3), "NISSAN"
		}, ReasonAwaitingStockSync},
		{"producto sin fuente", func(x *c) { x.ShippingStatus, x.SourceCode = "delivered", "" }, ""},
		{"enviado en Odoo es entregado", func(x *c) {
			x.ChannelCode, x.ShippingStatus, x.DeliveredDetectedAt = "ODOO", "shipped", at(3)
		}, ""},
		{"no entregado reciente", func(x *c) { x.ShippingStatus, x.NotDeliveredDetectedAt = "not_delivered", at(9) }, ReasonNotDelivered},
		{"no entregado vencido", func(x *c) { x.ShippingStatus, x.NotDeliveredDetectedAt = "not_delivered", at(10) }, ""},
		{"no entregado y luego cancelado", func(x *c) {
			x.OrderStatus, x.ShippingStatus, x.NotDeliveredDetectedAt = "cancelled", "cancelled", at(2)
		}, ReasonNotDelivered},
		{"acordar entrega", func(x *c) { x.ShippingStatus = "not_applicable" }, ReasonToBeAgreed},
		{"Odoo sin entrega física", func(x *c) { x.ChannelCode, x.ShippingStatus = "ODOO", "not_applicable" }, ""},
		{"estado desconocido", func(x *c) { x.ShippingStatus = "unknown" }, ReasonUnknown},
	}

	for _, tc := range cases {
		got := ""
		if hold := evaluate(candidate(tc.change), applied, testNow); hold != nil {
			got = hold.Reason
		}
		if got != tc.want {
			t.Errorf("%s: motivo = %q, se esperaba %q", tc.name, got, tc.want)
		}
	}
}

type fakeRepository struct {
	candidates []mysqlInfra.StockHoldCandidate
}

func (f fakeRepository) AppliedStockSyncs(context.Context) (map[string]time.Time, error) {
	return nil, nil
}

func (f fakeRepository) ListCandidates(context.Context, int64, time.Time) ([]mysqlInfra.StockHoldCandidate, error) {
	return f.candidates, nil
}

func TestReportGroupsByProduct(t *testing.T) {
	two := int64(2)
	service := &Service{now: func() time.Time { return testNow }, repository: fakeRepository{candidates: []mysqlInfra.StockHoldCandidate{
		candidate(func(c *mysqlInfra.StockHoldCandidate) { c.ProductStock, c.Quantity = 5, 2 }),
		candidate(func(c *mysqlInfra.StockHoldCandidate) { c.ProductStock, c.Quantity = 5, 1 }),
		candidate(func(c *mysqlInfra.StockHoldCandidate) { c.OrderStatus = "cancelled" }),
		candidate(func(c *mysqlInfra.StockHoldCandidate) { c.ProductID, c.ProductStock, c.Quantity = &two, 1, 4 }),
		candidate(func(c *mysqlInfra.StockHoldCandidate) { c.ProductID = nil }),
	}}}

	report, err := service.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Products) != 2 || len(report.Unlinked) != 1 {
		t.Fatalf("productos = %d, sin vincular = %d", len(report.Products), len(report.Unlinked))
	}
	// El que no alcanza va primero y su disponible no es negativo.
	short, enough := report.Products[0], report.Products[1]
	if short.ProductID != 2 || short.Reserved != 4 || short.Available != 0 {
		t.Errorf("faltante = %+v", short)
	}
	if enough.Reserved != 3 || enough.Available != 2 || len(enough.Lines) != 2 {
		t.Errorf("con existencia = %+v", enough)
	}
}
