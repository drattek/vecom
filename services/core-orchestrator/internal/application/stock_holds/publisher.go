package stockholds

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	channelListingsApp "core-orchestrator/internal/application/channel_listings"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	publishTick = time.Minute
	// publishBatch limita los productos por vuelta para no agotar la cuota de
	// las APIs de los marketplaces.
	publishBatch   = 50
	publishTimeout = 5 * time.Minute
	maxRetryDelay  = time.Hour
)

type pushStore interface {
	IsEnabled(ctx context.Context) (bool, error)
	SetEnabled(ctx context.Context, enabled bool, actorID int64) error
	List(ctx context.Context) ([]mysqlInfra.StockHoldPush, error)
	Save(ctx context.Context, push mysqlInfra.StockHoldPush, now time.Time) error
	PublishedConnectionIDs(ctx context.Context, productID int64) ([]int64, error)
}

type stockPusher interface {
	PushProductStock(ctx context.Context, productID, connectionID int64) (*channelListingsApp.RefreshListingsResult, error)
}

// Publisher envía a los canales los cambios de lo apartado. Compara lo que se
// debe enviar con lo último enviado, así que cubre ventas nuevas,
// cancelaciones, entregas y vencimientos sin depender de eventos.
type Publisher struct {
	holds  *Service
	store  pushStore
	pusher stockPusher
}

func NewPublisher(holds *Service, store *mysqlInfra.StockHoldPushRepository, pusher stockPusher) *Publisher {
	return &Publisher{holds: holds, store: store, pusher: pusher}
}

// PushStatus es la vista de la activación y de los envíos pendientes.
type PushStatus struct {
	Enabled bool `json:"enabled"`
	Pending int  `json:"pending"`
	Failed  int  `json:"failed"`
	// LastError es uno de los errores vigentes, como muestra.
	LastError *string `json:"lastError"`
}

func (p *Publisher) Status(ctx context.Context) (*PushStatus, error) {
	pushes, err := p.store.List(ctx)
	if err != nil {
		return nil, err
	}
	enabled, err := p.store.IsEnabled(ctx)
	if err != nil {
		return nil, err
	}
	status := &PushStatus{Enabled: enabled}
	for _, push := range pushes {
		if push.PushedSignature == push.TargetSignature {
			continue
		}
		if push.LastError != nil {
			status.Failed++
			status.LastError = push.LastError
		} else {
			status.Pending++
		}
	}
	return status, nil
}

// SetEnabled activa o apaga el envío. Al apagarlo, la siguiente vuelta devuelve
// a los canales la existencia sin restar.
func (p *Publisher) SetEnabled(ctx context.Context, enabled bool, actorID int64) error {
	return p.store.SetEnabled(ctx, enabled, actorID)
}

// Start revisa cada minuto. Bloquea hasta que ctx se cancela.
func (p *Publisher) Start(ctx context.Context) {
	ticker := time.NewTicker(publishTick)
	defer ticker.Stop()

	lastError := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		err := p.runOnce(ctx)
		switch {
		case err == nil:
			lastError = ""
		case ctx.Err() != nil:
			return
		// Sin las tablas todavía no hay nada que enviar.
		case errors.Is(err, mysqlInfra.ErrStockHoldPushSchemaMissing), errors.Is(err, mysqlInfra.ErrStockHoldsSchemaMissing):
		case err.Error() != lastError:
			lastError = err.Error()
			log.Printf("stock holds push: %v", err)
		}
	}
}

// targets devuelve la firma que debe tener cada producto con algo apartado;
// vacío con el envío apagado.
func (p *Publisher) targets(ctx context.Context) (map[int64]string, error) {
	enabled, err := p.store.IsEnabled(ctx)
	if err != nil || !enabled {
		return map[int64]string{}, err
	}
	_, lines, err := p.holds.holds(ctx, 0)
	if err != nil {
		return nil, err
	}
	byProduct := map[int64][]*Line{}
	for _, line := range lines {
		if line.ProductID != nil {
			byProduct[*line.ProductID] = append(byProduct[*line.ProductID], line)
		}
	}
	targets := make(map[int64]string, len(byProduct))
	for productID, productLines := range byProduct {
		targets[productID] = signature(productLines)
	}
	return targets, nil
}

// duePushes son los productos cuyo envío toca ahora. Un cambio nuevo se envía
// de inmediato aunque haya un reintento en espera.
func duePushes(targets map[int64]string, stored []mysqlInfra.StockHoldPush, now time.Time) []mysqlInfra.StockHoldPush {
	known := make(map[int64]bool, len(stored))
	due := make([]mysqlInfra.StockHoldPush, 0)
	for _, push := range stored {
		known[push.ProductID] = true
		target, ok := targets[push.ProductID]
		if !ok {
			target = noHolds
		}
		switch {
		case target != push.TargetSignature:
			// Aunque vuelva a lo último enviado se reenvía: un intento fallido
			// pudo llegar a algunas conexiones.
			push.TargetSignature, push.Attempts, push.NextAttemptAt, push.LastError = target, 0, nil, nil
		case push.PushedSignature == target && push.LastError == nil:
			continue
		case push.NextAttemptAt != nil && push.NextAttemptAt.After(now):
			continue
		}
		due = append(due, push)
	}
	for productID, target := range targets {
		if !known[productID] {
			due = append(due, mysqlInfra.StockHoldPush{ProductID: productID, TargetSignature: target, PushedSignature: noHolds})
		}
	}
	// Primero lo nuevo: los reintentos no deben retrasar una venta reciente.
	sort.Slice(due, func(i, j int) bool {
		if due[i].Attempts != due[j].Attempts {
			return due[i].Attempts < due[j].Attempts
		}
		return due[i].ProductID < due[j].ProductID
	})
	return due
}

func retryDelay(attempts int) time.Duration {
	return min(time.Minute<<min(attempts, 10), maxRetryDelay)
}

func (p *Publisher) runOnce(ctx context.Context) error {
	stored, err := p.store.List(ctx)
	if err != nil {
		return err
	}
	targets, err := p.targets(ctx)
	if err != nil {
		return err
	}
	due := duePushes(targets, stored, p.holds.now())
	if len(due) > publishBatch {
		due = due[:publishBatch]
	}

	for _, push := range due {
		// Se anota antes de enviar: si el proceso se detiene a la mitad, queda
		// pendiente y se reintenta.
		message := "envío interrumpido"
		push.LastError = &message
		if err := p.store.Save(ctx, push, p.holds.now()); err != nil {
			return err
		}

		pushErr := p.pushProduct(ctx, push.ProductID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := p.holds.now()
		if pushErr != nil {
			message := pushErr.Error()
			next := now.Add(retryDelay(push.Attempts))
			push.Attempts, push.NextAttemptAt, push.LastError = push.Attempts+1, &next, &message
			log.Printf("stock holds push: product %d: %v", push.ProductID, pushErr)
		} else {
			push.PushedSignature = push.TargetSignature
			push.Attempts, push.NextAttemptAt, push.LastError = 0, nil, nil
		}
		if err := p.store.Save(ctx, push, now); err != nil {
			return err
		}
	}
	return nil
}

// pushProduct envía precio y stock a todas las publicaciones del producto. Un
// fallo en una conexión no detiene a las demás.
func (p *Publisher) pushProduct(ctx context.Context, productID int64) error {
	connectionIDs, err := p.store.PublishedConnectionIDs(ctx, productID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()

	failures := make([]string, 0)
	for _, connectionID := range connectionIDs {
		result, err := p.pusher.PushProductStock(ctx, productID, connectionID)
		if errors.Is(err, channelListingsApp.ErrNoRefresherForChannel) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Sprintf("conexión %d: %v", connectionID, err))
			continue
		}
		for _, outcome := range result.Results {
			if outcome.Error != "" {
				failures = append(failures, fmt.Sprintf("conexión %d: %s", connectionID, outcome.Error))
			}
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, " | "))
	}
	return nil
}
