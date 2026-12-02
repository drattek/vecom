package mysql

import (
	"context"
	"fmt"
	"strings"
)

// The official_store_* columns of ecom_channel_product_map mirror what was last
// read from MercadoLibre (see 2026-12-02_listing_official_store.sql). They are
// deliberately left out of channelProductMapColumns: only the Official Store
// features depend on them.

// ListingStoreSnapshot is the Official Store just read for one listing row;
// OfficialStoreID nil means it isn't in a store.
type ListingStoreSnapshot struct {
	ListingID       int64
	ExternalID      string
	OfficialStoreID *int64
}

// ListingStoreSyncStatus counts a connection's live publications and how many of
// them have never had their store read (for their current external id).
type ListingStoreSyncStatus struct {
	Total  int64 `json:"total"`
	Unread int64 `json:"unread"`
}

// listingStoreLivePublication selects the rows that can belong to a store.
const listingStoreLivePublication = `connection_id = ? AND deleted_at IS NULL AND status <> 'closed'
	AND external_id IS NOT NULL AND external_id <> ''`

// listingStoreUnread matches a row whose store isn't known for its current
// publication.
const listingStoreUnread = `NOT (official_store_external_id <=> external_id)`

// SaveOfficialStores records the snapshots with a single statement. updated_at is
// kept as it was: reading a store is not activity on the listing.
func (r *ChannelProductMapRepository) SaveOfficialStores(ctx context.Context, snapshots []ListingStoreSnapshot) error {
	if len(snapshots) == 0 {
		return nil
	}

	var storeCases, externalCases strings.Builder
	storeArgs := make([]any, 0, len(snapshots)*2)
	externalArgs := make([]any, 0, len(snapshots)*2)
	idArgs := make([]any, 0, len(snapshots))
	for _, s := range snapshots {
		storeCases.WriteString(" WHEN ? THEN ?")
		externalCases.WriteString(" WHEN ? THEN ?")
		storeArgs = append(storeArgs, s.ListingID, s.OfficialStoreID)
		externalArgs = append(externalArgs, s.ListingID, s.ExternalID)
		idArgs = append(idArgs, s.ListingID)
	}
	args := append(append(storeArgs, externalArgs...), idArgs...)

	_, err := r.db.ExecContext(ctx, `
		UPDATE ecom_channel_product_map
		SET official_store_id = CASE id`+storeCases.String()+` END,
		    official_store_external_id = CASE id`+externalCases.String()+` END,
		    official_store_checked_at = NOW(),
		    updated_at = updated_at
		WHERE id IN (?`+strings.Repeat(", ?", len(snapshots)-1)+`)
	`, args...)
	if err != nil {
		return fmt.Errorf("error saving listing official stores: %w", err)
	}
	return nil
}

// OfficialStoreSyncStatus reports how complete the mirror is for a connection.
func (r *ChannelProductMapRepository) OfficialStoreSyncStatus(ctx context.Context, connectionID int64) (ListingStoreSyncStatus, error) {
	var status ListingStoreSyncStatus
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*), CAST(COALESCE(SUM(`+listingStoreUnread+`), 0) AS SIGNED)
		FROM ecom_channel_product_map
		WHERE `+listingStoreLivePublication, connectionID).Scan(&status.Total, &status.Unread)
	if err != nil {
		return status, fmt.Errorf("error counting official store reads of connection %d: %w", connectionID, err)
	}
	return status, nil
}

// FindPublicationsForStoreRead returns up to limit live publications of the
// connection with id greater than afterID, oldest first; onlyUnread skips the
// ones already read.
func (r *ChannelProductMapRepository) FindPublicationsForStoreRead(ctx context.Context, connectionID, afterID int64, onlyUnread bool, limit int) ([]ChannelProductMapDTO, error) {
	where := listingStoreLivePublication + ` AND id > ?`
	if onlyUnread {
		where += ` AND ` + listingStoreUnread
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT `+channelProductMapColumns+`
		FROM ecom_channel_product_map
		WHERE `+where+`
		ORDER BY id ASC
		LIMIT ?
	`, connectionID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("error querying publications of connection %d: %w", connectionID, err)
	}
	defer rows.Close()

	return scanChannelProductMapRows(rows)
}
