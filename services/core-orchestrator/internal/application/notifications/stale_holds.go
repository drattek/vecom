package notifications

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"core-orchestrator/internal/domain"
)

const (
	jobStaleStockHolds   = "stale_stock_holds"
	staleHoldsRetryDelay = 30 * time.Minute
)

// StaleHoldSource lo implementa stockholds.StaleChecker.
type StaleHoldSource interface {
	StaleHolds(ctx context.Context) ([]domain.StaleHold, error)
}

var staleShippingLabels = map[string]string{
	"pending": "pendiente", "ready_to_ship": "listo para enviar", "shipped": "enviado",
	"not_delivered": "no entregado", "not_applicable": "entrega por acordar",
}

func staleHoldsNotice(holds []domain.StaleHold, now time.Time) notice {
	header := fmt.Sprintf("⏳ Ventas de más de 90 días que siguen apartando stock: %d\nRevisa y actualiza su estado en la plataforma.", len(holds))
	n := notice{notificationType: TypeStaleStockHolds}

	lines := make([]string, 0, len(holds))
	rows := make([][]string, 0, len(holds))
	for _, hold := range holds {
		days := int(now.Sub(hold.OrderedAt).Hours() / 24)
		status, ok := staleShippingLabels[hold.ShippingStatus]
		if !ok {
			status = "desconocido"
		}
		quantity := strconv.FormatFloat(hold.Quantity, 'f', -1, 64)
		lines = append(lines, fmt.Sprintf("• %s · %s · %s × %s · envío %s · %d días",
			hold.ConnectionName, hold.Folio, hold.SKU, quantity, status, days))
		rows = append(rows, []string{hold.ConnectionName, hold.Folio, hold.SKU, quantity, status, strconv.Itoa(days)})
	}
	if full := header + "\n\n" + strings.Join(lines, "\n"); utf8.RuneCountInString(full) <= maxMessageRunes {
		n.text = full
		return n
	}
	n.text = header + "\n\nSon demasiadas para un mensaje: el detalle va en el archivo."
	n.attachmentName = "ventas-antiguas.csv"
	n.attachment = buildCSV([]string{"conexion", "folio", "sku", "piezas", "envio", "dias"}, rows)
	return n
}

// ScheduleStaleHolds revisa una vez al día, a la hora de los resúmenes, las
// ventas antiguas que apartan stock. Bloquea hasta que ctx se cancela.
func (s *Service) ScheduleStaleHolds(ctx context.Context, source StaleHoldSource) {
	s.runScheduled(ctx, jobStaleStockHolds, func(ctx context.Context) error {
		slot, err := s.dueSlot(ctx, summaryTimes)
		if err != nil {
			return err
		}
		return s.runSlot(ctx, jobStaleStockHolds, slot, staleHoldsRetryDelay, func(ctx context.Context) (jobWindow, error) {
			return jobWindow{}, s.sendStaleHolds(ctx, source)
		})
	})
}

func (s *Service) sendStaleHolds(ctx context.Context, source StaleHoldSource) error {
	holds, err := source.StaleHolds(ctx)
	if err != nil || len(holds) == 0 {
		return err
	}
	now := s.now()
	n := staleHoldsNotice(holds, now)
	log.Printf("notifications: %d venta(s) antigua(s) siguen apartando stock", len(holds))
	return s.inUnit(ctx, func(tx unit) error {
		return s.enqueue(ctx, tx, fmt.Sprintf("stale_stock_holds:%s", now.Format("2006-01-02")), n)
	})
}
