// Package stockholds calcula el stock apartado por ventas sin entregar
// (ADR 0014).
package stockholds

import (
	"strings"
	"time"

	salesApp "core-orchestrator/internal/application/sales"
	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// notDeliveredHold es cuánto sigue apartado un "no entregado".
const notDeliveredHold = 10 * 24 * time.Hour

// Motivos por los que una línea aparta stock.
const (
	ReasonToShip            = "to_ship"
	ReasonPendingPayment    = "pending_payment"
	ReasonInTransit         = "in_transit"
	ReasonAwaitingStockSync = "awaiting_stock_sync"
	ReasonNotDelivered      = "not_delivered"
	ReasonToBeAgreed        = "to_be_agreed"
	ReasonUnknown           = "unknown"
)

const (
	channelMercadoLibre = "MERCADOLIBRE"
	channelOdoo         = "ODOO"
)

// feedForSource es la sincronización que trae el stock de cada fuente; "" si
// ninguna.
func feedForSource(sourceCode string) string {
	switch strings.ToUpper(strings.TrimSpace(sourceCode)) {
	case "DYNAMICS":
		return domain.ErpFeedStock
	case "NISSAN":
		return domain.ErpFeedNissanStock
	}
	return ""
}

// Hold es el resultado de evaluar una línea. Until solo aplica a "no
// entregado".
type Hold struct {
	Reason string
	Until  *time.Time
}

// evaluate dice si la línea aparta stock; nil = no. applied es, por flujo,
// cuándo empezó a leer la última sincronización de stock aplicada. El orden de
// las reglas es el del ADR 0014.
func evaluate(c mysqlInfra.StockHoldCandidate, applied map[string]time.Time, now time.Time) *Hold {
	channel := strings.ToUpper(strings.TrimSpace(c.ChannelCode))
	external := strings.ToLower(strings.TrimSpace(c.ExternalStatus))

	if c.Fulfillment || (channel == channelOdoo && external == "draft") {
		return nil
	}

	delivered := c.ShippingStatus == salesApp.ShippingDelivered ||
		(channel == channelOdoo && c.ShippingStatus == salesApp.ShippingShipped)
	if delivered {
		feed := feedForSource(c.SourceCode)
		if feed == "" && c.ProductID != nil {
			return nil
		}
		detected := c.LastSyncedAt
		if c.DeliveredDetectedAt != nil {
			detected = *c.DeliveredDetectedAt
		}
		if startedAt, ok := applied[feed]; ok && startedAt.After(detected) {
			return nil
		}
		return &Hold{Reason: ReasonAwaitingStockSync}
	}

	if c.ShippingStatus == salesApp.ShippingNotDelivered || c.NotDeliveredDetectedAt != nil {
		detected := c.LastSyncedAt
		if c.NotDeliveredDetectedAt != nil {
			detected = *c.NotDeliveredDetectedAt
		}
		until := detected.Add(notDeliveredHold)
		if !now.Before(until) {
			return nil
		}
		return &Hold{Reason: ReasonNotDelivered, Until: &until}
	}

	if c.OrderStatus == salesApp.OrderCancelled || c.ShippingStatus == salesApp.ShippingCancelled {
		return nil
	}
	shipped := c.ShippingStatus == salesApp.ShippingShipped
	if !shipped && (c.PaymentStatus == salesApp.PaymentRejected || c.PaymentStatus == salesApp.PaymentRefunded) {
		return nil
	}
	if c.ShippingStatus == salesApp.ShippingNotApplicable {
		if channel == channelMercadoLibre {
			return &Hold{Reason: ReasonToBeAgreed}
		}
		return nil
	}

	switch {
	case shipped:
		return &Hold{Reason: ReasonInTransit}
	case c.PaymentStatus == salesApp.PaymentPending || c.OrderStatus == salesApp.OrderPending:
		return &Hold{Reason: ReasonPendingPayment}
	case c.OrderStatus == salesApp.StatusUnknown || c.ShippingStatus == salesApp.StatusUnknown:
		return &Hold{Reason: ReasonUnknown}
	}
	return &Hold{Reason: ReasonToShip}
}
