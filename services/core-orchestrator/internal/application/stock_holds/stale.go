package stockholds

import (
	"context"
	"log"
	"time"

	"core-orchestrator/internal/domain"
)

// staleAfter coincide con la antigüedad a partir de la cual el job de ventas
// deja de volver a consultar las abiertas.
const staleAfter = 90 * 24 * time.Hour

type salesRefresher interface {
	RefreshSales(ctx context.Context, connectionID int64, externalIDs []string) error
}

// StaleChecker vigila las ventas antiguas que siguen apartando stock.
type StaleChecker struct {
	holds *Service
	sales salesRefresher
}

func NewStaleChecker(holds *Service, sales salesRefresher) *StaleChecker {
	return &StaleChecker{holds: holds, sales: sales}
}

func (c *StaleChecker) staleLines(ctx context.Context) ([]*Line, error) {
	_, lines, err := c.holds.holds(ctx, 0)
	if err != nil {
		return nil, err
	}
	limit := c.holds.now().Add(-staleAfter)
	stale := make([]*Line, 0)
	for _, line := range lines {
		// Sin producto no aparta nada.
		if line.ProductID != nil && line.OrderedAt.Before(limit) {
			stale = append(stale, line)
		}
	}
	return stale, nil
}

// StaleHolds vuelve a consultar en su plataforma las ventas antiguas que
// apartan stock y devuelve las que siguen apartando. Sin ninguna no llama a los
// marketplaces.
func (c *StaleChecker) StaleHolds(ctx context.Context) ([]domain.StaleHold, error) {
	stale, err := c.staleLines(ctx)
	if err != nil || len(stale) == 0 {
		return nil, err
	}

	byConnection := map[int64][]string{}
	seen := map[int64]bool{}
	for _, line := range stale {
		if !seen[line.SaleID] {
			seen[line.SaleID] = true
			byConnection[line.ConnectionID] = append(byConnection[line.ConnectionID], line.ExternalID)
		}
	}
	for connectionID, externalIDs := range byConnection {
		// Si la consulta falla se avisa con lo que haya guardado.
		if err := c.sales.RefreshSales(ctx, connectionID, externalIDs); err != nil {
			log.Printf("stale stock holds: conexión %d: %v", connectionID, err)
		}
	}

	stale, err = c.staleLines(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]domain.StaleHold, 0, len(stale))
	for _, line := range stale {
		sku := ""
		if line.SKU != nil {
			sku = *line.SKU
		}
		result = append(result, domain.StaleHold{
			ConnectionName: line.ConnectionName, Folio: line.Folio, SKU: sku,
			Quantity: line.Quantity, ShippingStatus: line.ShippingStatus, OrderedAt: line.OrderedAt,
		})
	}
	return result, nil
}
