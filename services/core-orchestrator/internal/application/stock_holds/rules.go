// Package stockholds calcula el stock apartado por ventas sin entregar
// (ADR 0014).
package stockholds

import (
	"strings"
	"time"

	salesApp "core-orchestrator/internal/application/sales"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// notDeliveredHold es cuánto sigue apartado un "no entregado".
const notDeliveredHold = 10 * 24 * time.Hour

// Motivos por los que una línea aparta stock.
const (
	ReasonToShip         = "to_ship"
	ReasonPendingPayment = "pending_payment"
	ReasonInTransit      = "in_transit"
	ReasonNotDelivered   = "not_delivered"
	ReasonToBeAgreed     = "to_be_agreed"
	ReasonUnknown        = "unknown"
)

const (
	channelMercadoLibre = "MERCADOLIBRE"
	channelOdoo         = "ODOO"
)

// Hold es el resultado de evaluar una línea. Until solo aplica a "no
// entregado".
type Hold struct {
	Reason string
	Until  *time.Time
}

// paymentReturned: el pago se rechazó o se devolvió completo.
func paymentReturned(c mysqlInfra.StockHoldCandidate) bool {
	return c.PaymentStatus == salesApp.PaymentRejected || c.PaymentStatus == salesApp.PaymentRefunded
}

// evaluate dice si la línea aparta stock; nil = no. El orden de las reglas es el
// del ADR 0014.
func evaluate(c mysqlInfra.StockHoldCandidate, now time.Time) *Hold {
	channel := strings.ToUpper(strings.TrimSpace(c.ChannelCode))
	external := strings.ToLower(strings.TrimSpace(c.ExternalStatus))

	if c.Fulfillment || (channel == channelOdoo && external == "draft") {
		return nil
	}

	delivered := c.ShippingStatus == salesApp.ShippingDelivered ||
		(channel == channelOdoo && c.ShippingStatus == salesApp.ShippingShipped)
	// El cliente ya la tiene.
	if delivered {
		return nil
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
	if !shipped && paymentReturned(c) {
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
