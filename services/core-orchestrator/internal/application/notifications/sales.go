package notifications

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	// saleRegisteredWindow: cuánto después de registrarse todavía se avisa una
	// venta (cubre reinicios y caídas cortas).
	saleRegisteredWindow = 2 * time.Hour
	// saleMaxAge: una venta más antigua no es "nueva", aunque se registre ahora.
	saleMaxAge = 72 * time.Hour

	saleItemsInMessage = 5
	saleStatusCanceled = "cancelled"
)

type saleSource interface {
	NewSales(ctx context.Context, maxAge, registeredWithin time.Duration) ([]mysqlInfra.NewSaleDTO, error)
	SaleItems(ctx context.Context, saleID int64) ([]mysqlInfra.NewSaleItemDTO, error)
}

var saleOrderStatusLabels = map[string]string{
	"pending": "Pendiente", "confirmed": "Confirmada", saleStatusCanceled: "Cancelada",
}

var salePaymentStatusLabels = map[string]string{
	"pending": "Pendiente", "paid": "Pagado", "partially_refunded": "Reembolso parcial",
	"refunded": "Reembolsado", "rejected": "Rechazado",
}

func statusLabel(labels map[string]string, value string) string {
	if label, ok := labels[value]; ok {
		return label
	}
	return "Desconocido"
}

// checkNewSales envía un aviso por cada venta registrada hace poco. Se detecta
// leyendo la base: la dedupe_key por venta impide repetirlo, también cuando la
// venta se actualiza o tras un reinicio.
func (s *Service) checkNewSales(ctx context.Context) error {
	sales, err := s.sales.NewSales(ctx, saleMaxAge, saleRegisteredWindow)
	if err != nil {
		return err
	}
	for _, sale := range sales {
		if err := s.notifySale(ctx, sale); err != nil {
			return fmt.Errorf("sale %d: %w", sale.ID, err)
		}
	}
	return nil
}

func (s *Service) notifySale(ctx context.Context, sale mysqlInfra.NewSaleDTO) error {
	dedupeKey := "sale:" + strconv.FormatInt(sale.ID, 10)

	return s.inUnit(ctx, func(tx unit) error {
		// Quien activa el aviso no recibe las ventas registradas antes.
		n := notice{notificationType: TypeNewSale, since: sale.RegisteredAt}

		users, err := s.audience(ctx, tx, n)
		if err != nil {
			return err
		}
		pending := false
		for _, userID := range users {
			delivered, err := tx.Delivered(ctx, userID, dedupeKey)
			if err != nil {
				return err
			}
			pending = pending || !delivered
		}
		// El detalle solo se lee si hay a quién enviarlo.
		if !pending {
			return nil
		}

		items, err := s.sales.SaleItems(ctx, sale.ID)
		if err != nil {
			return err
		}
		location := time.Local
		if settings, err := s.settings.Get(ctx); err == nil {
			if loaded, err := time.LoadLocation(settings.Timezone); err == nil {
				location = loaded
			}
		}
		n.text = saleText(sale, items, location)
		return s.enqueue(ctx, tx, dedupeKey, n)
	})
}

// saleText describe la venta sin datos del cliente: el mensaje sale a un
// servicio externo (ADR 0012).
func saleText(sale mysqlInfra.NewSaleDTO, items []mysqlInfra.NewSaleItemDTO, location *time.Location) string {
	order := sale.OrderNumber
	if order == "" {
		order = sale.ExternalID
	}

	var text strings.Builder
	fmt.Fprintf(&text, "🛒 Venta nueva en %s\nOrden: %s\nFecha: %s",
		sale.ConnectionName, order, sale.OrderedAt.In(location).Format("02/01/2006 15:04"))

	if sale.TotalAmount != nil {
		fmt.Fprintf(&text, "\nTotal: $%.2f %s", *sale.TotalAmount, sale.CurrencyCode)
	} else {
		text.WriteString("\nTotal: sin dato todavía")
	}
	fmt.Fprintf(&text, "\nEstado: %s · Pago: %s",
		statusLabel(saleOrderStatusLabels, sale.OrderStatus), statusLabel(salePaymentStatusLabels, sale.PaymentStatus))

	if len(items) > 0 {
		text.WriteString("\n")
		for i, item := range items {
			if i == saleItemsInMessage {
				fmt.Fprintf(&text, "\n… y %d producto(s) más", len(items)-saleItemsInMessage)
				break
			}
			sku := item.SKU
			if sku == "" {
				sku = "sin SKU"
			}
			fmt.Fprintf(&text, "\n• %s × %s · %s", strconv.FormatFloat(item.Quantity, 'f', -1, 64), sku, truncate(item.Title, 120))
		}
	}
	return text.String()
}
