package domain

import (
	"context"
	"time"
)

// StockAvailability resta de la existencia lo apartado por ventas sin entregar
// (ADR 0014). Con el envío apagado devuelve la existencia tal cual. Un error
// significa que no se sabe cuánto hay disponible: no se debe enviar stock.
type StockAvailability interface {
	Available(ctx context.Context, productID, connectionID int64, physical int) (int, error)
}

// StaleHold es una venta antigua que sigue apartando stock.
type StaleHold struct {
	ConnectionName string
	Folio          string
	SKU            string
	Quantity       float64
	ShippingStatus string
	OrderedAt      time.Time
}
