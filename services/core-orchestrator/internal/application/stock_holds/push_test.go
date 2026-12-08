package stockholds

import (
	"context"
	"errors"
	"testing"
	"time"

	salesApp "core-orchestrator/internal/application/sales"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

func line(connectionID int64, channel, orderStatus, reason string, quantity float64) *Line {
	return &Line{ConnectionID: connectionID, ChannelCode: channel, OrderStatus: orderStatus, Reason: reason, Quantity: quantity}
}

func TestReservedForAndSignature(t *testing.T) {
	lines := []*Line{
		line(1, channelMercadoLibre, salesApp.OrderConfirmed, ReasonToShip, 2),
		line(3, channelOdoo, salesApp.OrderConfirmed, ReasonToShip, 3),
		line(3, channelOdoo, salesApp.OrderPending, ReasonPendingPayment, 1),
		line(3, channelOdoo, salesApp.OrderConfirmed, ReasonAwaitingStockSync, 4),
	}
	// MercadoLibre recibe todo restado, incluidas sus propias ventas.
	if got := reservedFor(lines, 1); got != 10 {
		t.Errorf("MercadoLibre: %d", got)
	}
	// Odoo solo deja de restar sus pedidos confirmados sin entregar.
	if got := reservedFor(lines, 3); got != 7 {
		t.Errorf("Odoo: %d", got)
	}
	if got := signature(lines); got != "10;3=7" {
		t.Errorf("firma = %q", got)
	}
	if got := signature(nil); got != noHolds {
		t.Errorf("firma vacía = %q", got)
	}
}

func TestDuePushes(t *testing.T) {
	now := time.Now()
	later, failure := now.Add(time.Hour), "error"
	stored := []mysqlInfra.StockHoldPush{
		{ProductID: 1, TargetSignature: "2", PushedSignature: "2"},
		{ProductID: 2, TargetSignature: "1", PushedSignature: "0", Attempts: 3, NextAttemptAt: &later, LastError: &failure},
		{ProductID: 3, TargetSignature: "1", PushedSignature: "0", Attempts: 3, NextAttemptAt: &later, LastError: &failure},
		{ProductID: 4, TargetSignature: "5", PushedSignature: "5"},
		// Falló al cambiar y volvió al valor anterior: se reenvía igual.
		{ProductID: 5, TargetSignature: "1", PushedSignature: "1", Attempts: 1, LastError: &failure},
	}
	due := duePushes(map[int64]string{1: "2", 2: "1", 3: "4", 5: "1", 6: "1"}, stored, now)

	got := map[int64]string{}
	for _, push := range due {
		got[push.ProductID] = push.TargetSignature
	}
	// 1 sin cambios; 2 espera su reintento; 3 cambió; 4 se liberó; 6 es nuevo.
	want := map[int64]string{3: "4", 4: noHolds, 5: "1", 6: "1"}
	if len(got) != len(want) {
		t.Fatalf("pendientes = %v", got)
	}
	for id, target := range want {
		if got[id] != target {
			t.Errorf("producto %d = %q, se esperaba %q", id, got[id], target)
		}
	}
	if retryDelay(0) != time.Minute || retryDelay(20) != maxRetryDelay {
		t.Error("espera de reintento")
	}
}

type fakeSettings struct {
	enabled bool
	err     error
}

func (f fakeSettings) IsEnabled(context.Context) (bool, error) { return f.enabled, f.err }

type fakeHolds struct {
	candidates []mysqlInfra.StockHoldCandidate
	err        error
}

func (f fakeHolds) AppliedStockSyncs(context.Context) (map[string]time.Time, error) {
	return nil, f.err
}

func (f fakeHolds) ListCandidates(context.Context, int64, time.Time) ([]mysqlInfra.StockHoldCandidate, error) {
	return f.candidates, f.err
}

func TestAvailableNeverHidesErrors(t *testing.T) {
	ctx := context.Background()
	failing := fakeHolds{err: errors.New("sin base")}

	off := &Service{repository: failing, settings: fakeSettings{}, now: time.Now}
	if got, err := off.Available(ctx, 1, 1, 5); err != nil || got != 5 {
		t.Errorf("apagado: %d, %v", got, err)
	}
	for name, service := range map[string]*Service{
		"configuración": {repository: fakeHolds{}, settings: fakeSettings{err: errors.New("x")}, now: time.Now},
		"apartado":      {repository: failing, settings: fakeSettings{enabled: true}, now: time.Now},
	} {
		if _, err := service.Available(ctx, 1, 1, 5); err == nil {
			t.Errorf("%s: se esperaba error", name)
		}
	}
}
