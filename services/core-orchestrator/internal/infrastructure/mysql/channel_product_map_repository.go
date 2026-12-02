package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrChannelProductMapNotFound = errors.New("channel product map not found")

// ChannelProductMapDTO is a single external listing a local product resolves
// to on a channel connection. VehicleFitmentID is nil for a "general"
// listing (no vehicle compatibility involved — e.g. apparel, or any listing
// on a connection that never lists more than once per product) and points
// at a specific ecom_vehicle_fitments row when the listing exists because of
// that particular compatibility (only meaningful on connections where
// ecom_channel_connections.allows_multiple_listings is true).
type ChannelProductMapDTO struct {
	ID               int64   `json:"id"`
	ListingTitle     *string `json:"listingTitle,omitempty"`
	ProductID        int64   `json:"productId"`
	ConnectionID     int64   `json:"connectionId"`
	VehicleFitmentID *int64  `json:"vehicleFitmentId,omitempty"`
	IsEnabled        bool    `json:"isEnabled"`
	ExternalID       *string `json:"externalId,omitempty"`
	// ExternalCategoryID is the marketplace's own category id the listing was
	// created under (e.g. MercadoLibre's category_id) — kept here so it can be
	// diffed against ecom_channel_category_map without re-fetching the
	// listing from the marketplace.
	ExternalCategoryID *string `json:"externalCategoryId,omitempty"`
	Status             string  `json:"status"`
	// PausedReason records why a 'paused' row is paused: 'user' means an admin
	// paused it from the dashboard (and later syncs must NOT reactivate it on
	// their own); 'zero_stock' means the refresher paused it automatically
	// because the connection has sync_zero_stock_as_paused and qty hit 0 (and
	// it SHOULD be reactivated when stock comes back). NULL whenever Status
	// isn't 'paused'.
	PausedReason *string    `json:"pausedReason,omitempty"`
	LastSyncedAt *time.Time `json:"lastSyncedAt,omitempty"`
	LastError    *string    `json:"lastError,omitempty"`
	CreatedBy    int64      `json:"createdBy"`
	UpdatedBy    *int64     `json:"updatedBy,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	DeletedAt    *time.Time `json:"deletedAt,omitempty"`
}

// UpsertChannelProductMapInput records (or refreshes) the external id a
// local product resolves to on a given connection, for a given vehicle
// fitment, once a sync succeeds. ecom_channel_product_map has a unique key
// on (product_id, connection_id, vehicle_fitment_key) — vehicle_fitment_key
// coalesces a nil VehicleFitmentID to 0, so a product still only ever maps
// to one external id per connection when VehicleFitmentID is nil, while
// still allowing one row per compatibility when it isn't.
type UpsertChannelProductMapInput struct {
	ProductID        int64
	ConnectionID     int64
	VehicleFitmentID *int64
	ListingTitle     string
	ExternalID       string
	// ExternalCategoryID is optional; pass the current value back through
	// (e.g. derefString(existing.ExternalCategoryID)) to leave it untouched
	// on calls — like a price/stock refresh — that don't resolve a category.
	ExternalCategoryID string
	Status             string
	// PausedReason is optional. Pass "zero_stock" (or "user") when Status is
	// "paused"; leave empty for every other status — the Upsert writes NULL
	// whenever Status isn't "paused" so a reactivation path doesn't leave a
	// stale reason behind.
	PausedReason string
	ActorID      int64
}

type ChannelProductMapRepository struct {
	db Querier
}

func NewChannelProductMapRepository(db Querier) *ChannelProductMapRepository {
	return &ChannelProductMapRepository{db: db}
}

const channelProductMapColumns = `
	id, listing_title, product_id, connection_id, vehicle_fitment_id, is_enabled, external_id, external_category_id, status, paused_reason,
	last_synced_at, last_error, created_by, updated_by, created_at, updated_at, deleted_at
`

// FindByProductAndConnection finds a product's general (non-fitment)
// listing on a connection — the row every Odoo-style single-listing sync
// reads and writes.
func (r *ChannelProductMapRepository) FindByProductAndConnection(ctx context.Context, productID, connectionID int64) (*ChannelProductMapDTO, error) {
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE product_id = ? AND connection_id = ? AND vehicle_fitment_id IS NULL AND deleted_at IS NULL
		LIMIT 1
	`

	return scanChannelProductMapRow(r.db.QueryRowContext(ctx, query, productID, connectionID))
}

// CountActiveListings returns how many live listings a product has on a
// connection — non-deleted rows whose status isn't 'closed' (a closed listing
// is treated as if it didn't exist, matching channel_listings' publishOne).
// ListingDiscoveryScheduler uses it to decide whether a product already has
// any publication on a connection before enqueueing it.
func (r *ChannelProductMapRepository) CountActiveListings(ctx context.Context, productID, connectionID int64) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM ecom_channel_product_map
		WHERE product_id = ? AND connection_id = ? AND deleted_at IS NULL AND status <> 'closed'
	`, productID, connectionID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("error counting active listings for product %d on connection %d: %w", productID, connectionID, err)
	}
	return count, nil
}

// FindByProductConnectionAndFitment finds the listing for one specific
// (product, connection, vehicle fitment) combination. vehicleFitmentID nil
// looks up the general listing, same as FindByProductAndConnection.
func (r *ChannelProductMapRepository) FindByProductConnectionAndFitment(ctx context.Context, productID, connectionID int64, vehicleFitmentID *int64) (*ChannelProductMapDTO, error) {
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE product_id = ? AND connection_id = ? AND vehicle_fitment_id <=> ? AND deleted_at IS NULL
		LIMIT 1
	`

	return scanChannelProductMapRow(r.db.QueryRowContext(ctx, query, productID, connectionID, vehicleFitmentID))
}

// FindAllByProductAndConnection returns every listing a product has on a
// connection — one row for the general listing, or one per vehicle fitment
// on connections where allows_multiple_listings is true.
func (r *ChannelProductMapRepository) FindAllByProductAndConnection(ctx context.Context, productID, connectionID int64) ([]ChannelProductMapDTO, error) {
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE product_id = ? AND connection_id = ? AND deleted_at IS NULL
		ORDER BY id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, productID, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error querying channel product map for product %d, connection %d: %w", productID, connectionID, err)
	}
	defer rows.Close()

	return scanChannelProductMapRows(rows)
}

// FindAllByConnectionID returns every listing recorded on a connection,
// across every product — used to refresh marketplace status/price/stock in
// bulk without touching other connections' listings.
func (r *ChannelProductMapRepository) FindAllByConnectionID(ctx context.Context, connectionID int64) ([]ChannelProductMapDTO, error) {
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE connection_id = ? AND deleted_at IS NULL
		ORDER BY id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error querying channel product map for connection %d: %w", connectionID, err)
	}
	defer rows.Close()

	return scanChannelProductMapRows(rows)
}

// FindByConnectionAndIDs returns the connection's rows among ids; ids belonging
// to another connection (or deleted) are simply absent from the result.
func (r *ChannelProductMapRepository) FindByConnectionAndIDs(ctx context.Context, connectionID int64, ids []int64) ([]ChannelProductMapDTO, error) {
	if len(ids) == 0 {
		return []ChannelProductMapDTO{}, nil
	}

	args := make([]any, 0, len(ids)+1)
	args = append(args, connectionID)
	for _, id := range ids {
		args = append(args, id)
	}
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE connection_id = ? AND deleted_at IS NULL
		  AND id IN (?` + strings.Repeat(", ?", len(ids)-1) + `)
		ORDER BY id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("error querying channel product map rows of connection %d: %w", connectionID, err)
	}
	defer rows.Close()

	return scanChannelProductMapRows(rows)
}

// ChannelSyncSummaryDTO is the dashboard summary shown on a channel's main
// page (before a specific connection is picked) — aggregated across every
// one of the channel's connections, not just one.
type ChannelSyncSummaryDTO struct {
	// Total is the count of distinct products with an active mapping
	// (status <> 'closed') to any connection of the channel.
	Total int64 `json:"total"`
	// WithoutIssues is the subset of Total whose mapping status is 'synced'.
	WithoutIssues int64 `json:"withoutIssues"`
	// UnderReview is the subset of Total whose mapping status is
	// 'under_review'.
	UnderReview   int64                       `json:"underReview"`
	Brands        []ChannelSyncBrandDTO       `json:"brands"`
	RecentlyAdded []ChannelSyncRecentAddedDTO `json:"recentlyAdded"`
}

type ChannelSyncBrandDTO struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// ChannelSyncRecentAddedDTO is one day (Date, "YYYY-MM-DD") in the recent
// window that had at least one product newly mapped to the channel, with how
// many.
type ChannelSyncRecentAddedDTO struct {
	Date  string `json:"date"`
	Count int64  `json:"count"`
}

// channelSyncSummaryRecentDays bounds how far back GetChannelSyncSummary
// looks for RecentlyAdded.
const channelSyncSummaryRecentDays = 30

// GetChannelSyncSummary aggregates ecom_channel_product_map across every
// connection belonging to channelID (soft-deleted connections and mappings,
// and mappings with status 'closed', are excluded throughout) for the
// channel's dashboard: totals by status, the distinct brands represented,
// and a day-by-day count of products newly mapped in the last
// channelSyncSummaryRecentDays days.
func (r *ChannelProductMapRepository) GetChannelSyncSummary(ctx context.Context, channelID int64) (*ChannelSyncSummaryDTO, error) {
	summary := &ChannelSyncSummaryDTO{
		Brands:        make([]ChannelSyncBrandDTO, 0),
		RecentlyAdded: make([]ChannelSyncRecentAddedDTO, 0),
	}

	countsQuery := `
		SELECT
			COUNT(DISTINCT cpm.product_id) AS total,
			COUNT(DISTINCT CASE WHEN cpm.status = 'synced' THEN cpm.product_id END) AS without_issues,
			COUNT(DISTINCT CASE WHEN cpm.status = 'under_review' THEN cpm.product_id END) AS under_review
		FROM ecom_channel_product_map cpm
		JOIN ecom_channel_connections cc ON cc.id = cpm.connection_id AND cc.deleted_at IS NULL
		WHERE cc.channel_id = ? AND cpm.deleted_at IS NULL AND cpm.status <> 'closed'
	`
	err := r.db.QueryRowContext(ctx, countsQuery, channelID).Scan(&summary.Total, &summary.WithoutIssues, &summary.UnderReview)
	if err != nil {
		return nil, fmt.Errorf("error counting channel sync summary for channel %d: %w", channelID, err)
	}

	brandsQuery := `
		SELECT DISTINCT b.id, b.name
		FROM ecom_channel_product_map cpm
		JOIN ecom_channel_connections cc ON cc.id = cpm.connection_id AND cc.deleted_at IS NULL
		JOIN ecom_products p ON p.id = cpm.product_id AND p.deleted_at IS NULL
		JOIN ecom_brands b ON b.id = p.brand_id AND b.deleted_at IS NULL
		WHERE cc.channel_id = ? AND cpm.deleted_at IS NULL AND cpm.status <> 'closed'
		ORDER BY b.name ASC
	`
	brandRows, err := r.db.QueryContext(ctx, brandsQuery, channelID)
	if err != nil {
		return nil, fmt.Errorf("error listing synced brands for channel %d: %w", channelID, err)
	}
	defer brandRows.Close()

	for brandRows.Next() {
		var brand ChannelSyncBrandDTO
		if err := brandRows.Scan(&brand.ID, &brand.Name); err != nil {
			return nil, fmt.Errorf("error scanning synced brand for channel %d: %w", channelID, err)
		}
		summary.Brands = append(summary.Brands, brand)
	}
	if err := brandRows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating synced brands for channel %d: %w", channelID, err)
	}

	recentQuery := `
		SELECT DATE(cpm.created_at) AS added_on, COUNT(DISTINCT cpm.product_id) AS added_count
		FROM ecom_channel_product_map cpm
		JOIN ecom_channel_connections cc ON cc.id = cpm.connection_id AND cc.deleted_at IS NULL
		WHERE cc.channel_id = ? AND cpm.deleted_at IS NULL AND cpm.status <> 'closed'
		  AND cpm.created_at >= (CURDATE() - INTERVAL ? DAY)
		GROUP BY DATE(cpm.created_at)
		ORDER BY added_on DESC
	`
	recentRows, err := r.db.QueryContext(ctx, recentQuery, channelID, channelSyncSummaryRecentDays)
	if err != nil {
		return nil, fmt.Errorf("error listing recently added products for channel %d: %w", channelID, err)
	}
	defer recentRows.Close()

	for recentRows.Next() {
		var day time.Time
		var count int64
		if err := recentRows.Scan(&day, &count); err != nil {
			return nil, fmt.Errorf("error scanning recently added products for channel %d: %w", channelID, err)
		}
		summary.RecentlyAdded = append(summary.RecentlyAdded, ChannelSyncRecentAddedDTO{
			Date:  day.Format("2006-01-02"),
			Count: count,
		})
	}
	if err := recentRows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating recently added products for channel %d: %w", channelID, err)
	}

	return summary, nil
}

// FindByConnectionAndExternalID resolves the local product a marketplace
// listing id maps to on a connection — used when a caller only has the
// external item id (e.g. copying compatibilities between two MercadoLibre
// items by their item ids) and needs the corresponding ecom_products row.
func (r *ChannelProductMapRepository) FindByConnectionAndExternalID(ctx context.Context, connectionID int64, externalID string) (*ChannelProductMapDTO, error) {
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE connection_id = ? AND external_id = ? AND deleted_at IS NULL
		ORDER BY id ASC
		LIMIT 1
	`

	return scanChannelProductMapRow(r.db.QueryRowContext(ctx, query, connectionID, externalID))
}

func (r *ChannelProductMapRepository) findByID(ctx context.Context, id int64) (*ChannelProductMapDTO, error) {
	query := `
		SELECT ` + channelProductMapColumns + `
		FROM ecom_channel_product_map
		WHERE id = ? AND deleted_at IS NULL
	`

	return scanChannelProductMapRow(r.db.QueryRowContext(ctx, query, id))
}

// Upsert creates the mapping row for a (product, connection, vehicle
// fitment) combination on first successful sync, or refreshes its external
// id/status/last_synced_at on subsequent ones.
func (r *ChannelProductMapRepository) Upsert(ctx context.Context, input UpsertChannelProductMapInput) (*ChannelProductMapDTO, error) {
	existing, err := r.FindByProductConnectionAndFitment(ctx, input.ProductID, input.ConnectionID, input.VehicleFitmentID)
	if err != nil && !errors.Is(err, ErrChannelProductMapNotFound) {
		return nil, fmt.Errorf("error loading channel product map: %w", err)
	}

	pausedReason := observedPausedReason(input.Status, input.PausedReason)

	if existing == nil {
		query := `
			INSERT INTO ecom_channel_product_map
				(product_id, connection_id, vehicle_fitment_id, listing_title, external_id, external_category_id, status, paused_reason, last_synced_at, created_by)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, NOW(), ?)
		`

		result, err := r.db.ExecContext(ctx,
			query,
			input.ProductID,
			input.ConnectionID,
			input.VehicleFitmentID,
			nullableString(input.ListingTitle),
			input.ExternalID,
			nullableString(input.ExternalCategoryID),
			input.Status,
			pausedReason,
			input.ActorID,
		)
		if err != nil {
			return nil, fmt.Errorf("error creating channel product map: %w", err)
		}

		id, err := result.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("error getting last insert id: %w", err)
		}

		return r.findByID(ctx, id)
	}

	query := `
		UPDATE ecom_channel_product_map
		SET listing_title = ?, external_id = ?, external_category_id = ?, status = ?, paused_reason = ?, last_synced_at = NOW(), last_error = NULL, updated_by = ?
		WHERE id = ?
	`

	if _, err := r.db.ExecContext(ctx, query, nullableString(input.ListingTitle), input.ExternalID, nullableString(input.ExternalCategoryID), input.Status, pausedReason, input.ActorID, existing.ID); err != nil {
		return nil, fmt.Errorf("error updating channel product map: %w", err)
	}

	return r.findByID(ctx, existing.ID)
}

// pausedReasonForStatus coerces the (status, pausedReason) pair the caller
// supplied into the single value we persist, so a reason only ever lives on a
// row whose status is actually "paused" and a reactivation always clears it.
// Called from Upsert and SetPausedReason — SetStatus clears it on its own.
func pausedReasonForStatus(status, pausedReason string) any {
	if status != "paused" {
		return nil
	}
	switch pausedReason {
	case "user", "zero_stock":
		return pausedReason
	default:
		return nil
	}
}

// UpdateStatus persists a refreshed status for an already-known row (e.g.
// after polling the marketplace) without touching its title or external id.
// Only passes a non-nil paused_reason when the new status is 'paused' AND
// pausedReason is one of ('user','zero_stock'); every other combination
// resets the column to NULL so a reactivation never leaves the stale reason
// of a previous pause lying around.
func (r *ChannelProductMapRepository) UpdateStatus(ctx context.Context, id int64, status, pausedReason string) error {
	query := `UPDATE ecom_channel_product_map SET status = ?, paused_reason = ?, last_synced_at = NOW() WHERE id = ?`

	if _, err := r.db.ExecContext(ctx, query, status, pausedReasonForStatus(status, pausedReason), id); err != nil {
		return fmt.Errorf("error updating channel product map status: %w", err)
	}

	return nil
}

// MarketplaceStateInput es lo que se leyó del marketplace sobre una
// publicación.
type MarketplaceStateInput struct {
	Status       string
	PausedReason string
	// ExternalCategoryID vacío conserva la categoría guardada.
	ExternalCategoryID string
	ActorID            int64
}

// ApplyMarketplaceState refleja el estado leído del marketplace. Como no envía
// nada, no toca last_synced_at (marca el último envío de precio/stock: los
// refrescos omiten lo que no cambió después de esa fecha) ni last_error.
func (r *ChannelProductMapRepository) ApplyMarketplaceState(ctx context.Context, id int64, input MarketplaceStateInput) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE ecom_channel_product_map
		SET status = ?, paused_reason = ?, external_category_id = COALESCE(?, external_category_id), updated_by = ?
		WHERE id = ?
	`, input.Status, observedPausedReason(input.Status, input.PausedReason),
		nullableString(input.ExternalCategoryID), input.ActorID, id)
	if err != nil {
		return fmt.Errorf("error saving marketplace state of channel product map %d: %w", id, err)
	}
	return nil
}

// observedPausedReason es como pausedReasonForStatus, pero además conserva
// 'zero_stock' en under_review, para recuperarlo si vuelve a pausada. Quien lee
// el motivo exige además el estado 'paused'.
func observedPausedReason(status, pausedReason string) any {
	if status == "under_review" && pausedReason == "zero_stock" {
		return pausedReason
	}
	return pausedReasonForStatus(status, pausedReason)
}

// SetLastError stamps the most recent refresh/resync failure on a row
// without touching its status. Upsert clears it on the next success.
func (r *ChannelProductMapRepository) SetLastError(ctx context.Context, id int64, message string) error {
	if _, err := r.db.ExecContext(ctx, `UPDATE ecom_channel_product_map SET last_error = ? WHERE id = ?`, nullableString(message), id); err != nil {
		return fmt.Errorf("error setting channel product map last_error: %w", err)
	}
	return nil
}

func nullableString(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func scanChannelProductMapRow(row *sql.Row) (*ChannelProductMapDTO, error) {
	m, err := scanChannelProductMap(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrChannelProductMapNotFound
		}
		return nil, err
	}

	return &m, nil
}

func scanChannelProductMapRows(rows *sql.Rows) ([]ChannelProductMapDTO, error) {
	maps := make([]ChannelProductMapDTO, 0)
	for rows.Next() {
		m, err := scanChannelProductMap(rows)
		if err != nil {
			return nil, err
		}
		maps = append(maps, m)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating channel product map rows: %w", err)
	}

	return maps, nil
}

func scanChannelProductMap(scanner interface{ Scan(dest ...any) error }) (ChannelProductMapDTO, error) {
	var m ChannelProductMapDTO
	var listingTitle sql.NullString
	var vehicleFitmentID sql.NullInt64
	var externalID sql.NullString
	var externalCategoryID sql.NullString
	var pausedReason sql.NullString
	var lastSyncedAt sql.NullTime
	var lastError sql.NullString
	var updatedBy sql.NullInt64
	var deletedAt sql.NullTime

	err := scanner.Scan(
		&m.ID,
		&listingTitle,
		&m.ProductID,
		&m.ConnectionID,
		&vehicleFitmentID,
		&m.IsEnabled,
		&externalID,
		&externalCategoryID,
		&m.Status,
		&pausedReason,
		&lastSyncedAt,
		&lastError,
		&m.CreatedBy,
		&updatedBy,
		&m.CreatedAt,
		&m.UpdatedAt,
		&deletedAt,
	)
	if err != nil {
		return ChannelProductMapDTO{}, fmt.Errorf("error scanning channel product map: %w", err)
	}

	if listingTitle.Valid {
		m.ListingTitle = &listingTitle.String
	}
	if vehicleFitmentID.Valid {
		m.VehicleFitmentID = &vehicleFitmentID.Int64
	}
	if externalID.Valid {
		m.ExternalID = &externalID.String
	}
	if externalCategoryID.Valid {
		m.ExternalCategoryID = &externalCategoryID.String
	}
	if pausedReason.Valid {
		m.PausedReason = &pausedReason.String
	}
	if lastSyncedAt.Valid {
		m.LastSyncedAt = &lastSyncedAt.Time
	}
	if lastError.Valid {
		m.LastError = &lastError.String
	}
	if updatedBy.Valid {
		m.UpdatedBy = &updatedBy.Int64
	}
	if deletedAt.Valid {
		m.DeletedAt = &deletedAt.Time
	}

	return m, nil
}
