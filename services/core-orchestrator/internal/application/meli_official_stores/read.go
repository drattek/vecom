package meli_official_stores

import (
	"context"
	"fmt"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// readBatchSize is how many publications one ReadBatch reads (5 calls to
// MercadoLibre), small enough to stay within a request and show progress.
const readBatchSize = 100

// ReadBatchResult reports one step of reading a connection's stores. Unresolved
// counts publications MercadoLibre didn't report; they stay as they were.
type ReadBatchResult struct {
	Processed   int   `json:"processed"`
	Unresolved  int   `json:"unresolved"`
	NextAfterID int64 `json:"nextAfterId"`
	Done        bool  `json:"done"`
}

// ReadStatus reports how many publications of the connection still have no
// stored Official Store.
func (s *Service) ReadStatus(ctx context.Context, connectionID int64) (mysqlInfra.ListingStoreSyncStatus, error) {
	if connectionID <= 0 {
		return mysqlInfra.ListingStoreSyncStatus{}, ErrInvalidConnection
	}
	return s.listings.OfficialStoreSyncStatus(ctx, connectionID)
}

// ReadBatch reads from MercadoLibre and stores the Official Store of the next
// publications after afterID; onlyUnread skips the ones already stored. The
// cursor always advances, so a publication MercadoLibre can't resolve never
// makes the caller loop.
func (s *Service) ReadBatch(ctx context.Context, connectionID, afterID int64, onlyUnread bool) (*ReadBatchResult, error) {
	token, err := s.accessToken(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	rows, err := s.listings.FindPublicationsForStoreRead(ctx, connectionID, afterID, onlyUnread, readBatchSize)
	if err != nil {
		return nil, fmt.Errorf("error loading publications of connection %d: %w", connectionID, err)
	}

	result := &ReadBatchResult{Processed: len(rows), NextAfterID: afterID, Done: len(rows) < readBatchSize}
	if len(rows) == 0 {
		return result, nil
	}
	result.NextAfterID = rows[len(rows)-1].ID

	externalIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		externalIDs = append(externalIDs, externalID(row))
	}
	live, err := s.items.GetItemsOfficialStore(ctx, token, externalIDs)
	if err != nil {
		return nil, fmt.Errorf("error reading official stores from mercadolibre: %w", err)
	}
	read := snapshots(rows, live)
	result.Unresolved = len(rows) - len(read)
	if err := s.listings.SaveOfficialStores(ctx, read); err != nil {
		return nil, err
	}
	return result, nil
}
