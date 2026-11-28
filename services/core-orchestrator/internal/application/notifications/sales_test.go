package notifications

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

type fakeSales struct {
	sales     []mysqlInfra.NewSaleDTO
	items     map[int64][]mysqlInfra.NewSaleItemDTO
	itemReads int
}

func (f *fakeSales) NewSales(context.Context, time.Duration, time.Duration) ([]mysqlInfra.NewSaleDTO, error) {
	return f.sales, nil
}

func (f *fakeSales) SaleItems(_ context.Context, id int64) ([]mysqlInfra.NewSaleItemDTO, error) {
	f.itemReads++
	return f.items[id], nil
}

func newSale(id int64, registeredAt time.Time) mysqlInfra.NewSaleDTO {
	total := 1234.5
	return mysqlInfra.NewSaleDTO{
		ID: id, ConnectionName: "ML Cuenta 1", ExternalID: fmt.Sprintf("ext-%d", id), OrderNumber: fmt.Sprintf("200%d", id),
		OrderStatus: "confirmed", PaymentStatus: "paid", CurrencyCode: "MXN", TotalAmount: &total,
		OrderedAt: time.Date(2026, 11, 28, 17, 5, 0, 0, time.UTC), RegisteredAt: registeredAt,
	}
}

func newSalesService(source *fakeSales) (*Service, *memoryStore, *fakeSettings) {
	service, store, settings := newEventService()
	service.sales = source
	return service, store, settings
}

func checkSales(t *testing.T, service *Service) {
	t.Helper()
	if err := service.checkNewSales(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestEachNewSaleIsNotifiedOnce(t *testing.T) {
	source := &fakeSales{sales: []mysqlInfra.NewSaleDTO{newSale(1, testNow), newSale(2, testNow)}}
	service, store, _ := newSalesService(source)

	checkSales(t, service)
	checkSales(t, service)
	// Una venta actualizada sigue siendo la misma.
	source.sales[0].PaymentStatus = "refunded"
	source.sales = append(source.sales, newSale(3, testNow))
	checkSales(t, service)

	assertMessages(t, store, "2001", "2002", "2003")
	if source.itemReads != 3 {
		t.Errorf("item reads = %d: details are only read when there is something to send", source.itemReads)
	}
}

func TestSaleMessageHasDetailsWithoutCustomerData(t *testing.T) {
	loc, err := time.LoadLocation("America/Mexico_City")
	if err != nil {
		t.Skip("timezone database not available")
	}
	items := []mysqlInfra.NewSaleItemDTO{{SKU: "ABC-1", Title: "Filtro de aceite", Quantity: 2}}
	for i := range 6 {
		items = append(items, mysqlInfra.NewSaleItemDTO{Title: fmt.Sprintf("Extra %d", i), Quantity: 1.5})
	}

	text := saleText(newSale(7, testNow), items, loc)

	for _, want := range []string{
		"ML Cuenta 1", "Orden: 2007", "28/11/2026 11:05", "$1234.50 MXN",
		"Confirmada · Pago: Pagado", "• 2 × ABC-1 · Filtro de aceite", "1.5 × sin SKU", "y 2 producto(s) más",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}

	sale := newSale(8, testNow)
	sale.TotalAmount, sale.OrderNumber, sale.PaymentStatus = nil, "", "unknown"
	text = saleText(sale, nil, loc)
	for _, want := range []string{"Orden: ext-8", "sin dato todavía", "Pago: Desconocido"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
}

func TestSubscribingDoesNotSendEarlierSales(t *testing.T) {
	source := &fakeSales{sales: []mysqlInfra.NewSaleDTO{
		newSale(1, testNow.Add(-time.Hour)),
		newSale(2, testNow.Add(time.Minute)),
	}}
	service, store, _ := newSalesService(source)
	store.recipients = []mysqlInfra.NotificationRecipientDTO{{UserID: 1, Role: domain.AdminRole, SubscribedAt: testNow}}

	checkSales(t, service)

	assertMessages(t, store, "2002")
}

func TestNewSaleNeedsSalesPermission(t *testing.T) {
	source := &fakeSales{sales: []mysqlInfra.NewSaleDTO{newSale(1, testNow)}}
	service, store, _ := newSalesService(source)
	store.recipients = []mysqlInfra.NotificationRecipientDTO{{UserID: 2}, {UserID: 3}}
	store.permissions = map[int64][]string{2: {"sales.view"}, 3: {"dashboard.view"}}

	checkSales(t, service)

	if len(store.deliveries) != 1 || store.deliveries[0].UserID != 2 {
		t.Fatalf("deliveries = %+v", store.deliveries)
	}
}
