package sales

import (
	"context"
	"fmt"
	"time"
)

// RefreshSales vuelve a consultar ventas ya guardadas, sin importar su
// antigüedad, y guarda su estado (ADR 0014). No mueve el cursor de la conexión.
func (s *SyncService) RefreshSales(ctx context.Context, connectionID int64, externalIDs []string) error {
	reader, err := s.readerFor(ctx, connectionID)
	if err != nil {
		return err
	}
	if reader == nil {
		return ErrConnectionNotSyncable
	}
	session, err := reader.Open(ctx, connectionID)
	if err != nil {
		return fmt.Errorf("no se pudo abrir la conexión: %w", err)
	}
	progress := &runProgress{processed: make(map[string]bool)}
	if err := session.Lookup(ctx, externalIDs, s.handler(connectionID, time.Time{}, nil, false, progress)); err != nil {
		return err
	}
	if progress.failed > 0 {
		return fmt.Errorf("%d venta(s) no se pudieron consultar. Primer error: %s", progress.failed, progress.firstError)
	}
	return nil
}
