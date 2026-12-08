package stockholds

import (
	"context"
	"fmt"
	"sort"
	"strings"

	salesApp "core-orchestrator/internal/application/sales"
)

// noHolds es la firma de un producto sin nada que restar.
const noHolds = "0"

type settingsStore interface {
	IsEnabled(ctx context.Context) (bool, error)
}

// reservedByOwnChannel: Odoo ya aparta por su cuenta sus pedidos confirmados
// sin entregar, porque lo que se le escribe es la existencia física. Un pedido
// sin confirmar no lo aparta, y uno entregado ya lo descontó.
func reservedByOwnChannel(line *Line, connectionID int64) bool {
	return line.ConnectionID == connectionID &&
		strings.EqualFold(line.ChannelCode, channelOdoo) &&
		line.OrderStatus == salesApp.OrderConfirmed &&
		line.Reason != ReasonAwaitingStockSync
}

// reservedFor es lo que se resta de la existencia al enviar a connectionID.
// MercadoLibre recibe todo restado, incluidas sus propias ventas: el envío es un
// número absoluto que si no las volvería a subir.
func reservedFor(lines []*Line, connectionID int64) int64 {
	total := 0.0
	for _, line := range lines {
		if !reservedByOwnChannel(line, connectionID) {
			total += line.Quantity
		}
	}
	return wholeUnits(total)
}

// signature resume lo que recibiría cada conexión; si cambia hay que reenviar.
func signature(lines []*Line) string {
	if len(lines) == 0 {
		return noHolds
	}
	own := map[int64]bool{}
	for _, line := range lines {
		if reservedByOwnChannel(line, line.ConnectionID) {
			own[line.ConnectionID] = true
		}
	}
	ids := make([]int64, 0, len(own))
	for id := range own {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	var result strings.Builder
	// La conexión 0 no existe: es lo que reciben las demás.
	fmt.Fprintf(&result, "%d", reservedFor(lines, 0))
	for _, id := range ids {
		fmt.Fprintf(&result, ";%d=%d", id, reservedFor(lines, id))
	}
	return result.String()
}

// Available implementa domain.StockAvailability.
func (s *Service) Available(ctx context.Context, productID, connectionID int64, physical int) (int, error) {
	enabled, err := s.settings.IsEnabled(ctx)
	if err != nil {
		return 0, err
	}
	if !enabled {
		return physical, nil
	}
	_, lines, err := s.holds(ctx, productID)
	if err != nil {
		return 0, fmt.Errorf("error calculating reserved stock of product %d: %w", productID, err)
	}
	return max(0, physical-int(reservedFor(lines, connectionID))), nil
}
