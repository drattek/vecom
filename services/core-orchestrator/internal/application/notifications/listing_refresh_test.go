package notifications

import (
	"context"
	"strings"
	"testing"
	"time"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

func TestListingRefreshReportPerChannel(t *testing.T) {
	service, store, _ := newEventService()
	store.connections = []mysqlInfra.ChannelConnectionDTO{
		{ID: 1, Name: "Tienda ML", ChannelCode: "MERCADOLIBRE"},
		{ID: 3, Name: "Odoo producción", ChannelCode: "ODOO"},
		{ID: 4, Name: "Otro", ChannelCode: "AMAZON"},
	}
	ctx := context.Background()
	run := func(connectionID int64) {
		service.ListingRefreshFinished(ctx, domain.ListingRefreshResult{
			ConnectionID: connectionID, Feed: domain.ErpFeedStock,
			Total: 10, Updated: 4, Skipped: 6, Duration: 65 * time.Second,
		})
	}

	run(1)
	run(3)
	run(4) // sin reporte para su canal

	assertMessages(t, store,
		"✅ Terminó la actualización automática de precio y stock en MercadoLibre.",
		"✅ Terminó la actualización automática de precio y stock en Odoo.")
	if store.deliveries[0].NotificationType != TypeMeliRefreshFinished || store.deliveries[1].NotificationType != TypeOdooRefreshFinished {
		t.Errorf("types = %q, %q", store.deliveries[0].NotificationType, store.deliveries[1].NotificationType)
	}
	for _, fragment := range []string{"Tienda ML", "stock del ERP", "1 min 5 s", "revisadas: 10", "Actualizadas: 4", "omitidas: 6", "Con error: 0"} {
		if !strings.Contains(store.deliveries[0].Message, fragment) {
			t.Errorf("message %q lacks %q", store.deliveries[0].Message, fragment)
		}
	}
}

func TestListingRefreshReportErrors(t *testing.T) {
	service, store, _ := newEventService()
	store.connections = []mysqlInfra.ChannelConnectionDTO{{ID: 1, Name: "Tienda ML", ChannelCode: "MERCADOLIBRE"}}
	ctx := context.Background()

	failures := []domain.ListingRefreshFailure{{SKU: "A"}, {SKU: "B"}, {SKU: "C"}, {SKU: "D"}}
	for i := range failures {
		failures[i].Error = "rechazado access_token=APP_USR-123"
	}
	service.ListingRefreshFinished(ctx, domain.ListingRefreshResult{ConnectionID: 1, Total: 4, Failures: failures})

	assertMessages(t, store, "🟠 Terminó con errores")
	if store.deliveries[0].AttachmentName == "" {
		t.Errorf("more failures than samples must be attached")
	}
	if strings.Contains(store.deliveries[0].Message+string(store.deliveries[0].AttachmentContent), "APP_USR-123") {
		t.Errorf("secrets must be removed")
	}

	store.deliveries = nil
	service.now = func() time.Time { return testNow.Add(time.Minute) }
	service.ListingRefreshFinished(ctx, domain.ListingRefreshResult{ConnectionID: 1, Error: "error syncing listing status"})

	assertMessages(t, store, "🔴 No se completó")
	if strings.Contains(store.deliveries[0].Message, "revisadas") {
		t.Errorf("an unfinished run has no counts: %q", store.deliveries[0].Message)
	}
}
