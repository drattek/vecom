// Package channel_listings publishes brand-new marketplace listings for a
// batch of SKUs against a single channel connection, dispatching to
// whichever Publisher is registered for that connection's channel code
// (ecom_channels.code). The same publish path is driven two ways: directly by
// the CreateListings endpoint, and one (product, connection) pair at a time
// by workers.MarketplaceWorker via PublishQueuedProduct, for the rows
// ListingDiscoveryScheduler enqueues. It only ever creates listings: a
// (product, connection, vehicle fitment) combination that already has a row
// in ecom_channel_product_map is skipped, never updated — except when that
// row's status is channelProductMapStatusClosed (see publishOne), which is
// treated as if no listing existed at all, so a permanently dead listing
// (e.g. MercadoLibre "under_review"/"forbidden", folded to "closed" by
// application/sync's foldMercadoLibreStatus) can be republished. It is
// entirely independent from the MercadoLibre Upload/UpdatePricesAndStock
// flows in application/sync.
package channel_listings

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	// resyncDetachedTimeout bounds a manual resync that keeps running after the
	// HTTP client gave up (see ResyncProductListings).
	resyncDetachedTimeout = 10 * time.Minute
	// publishDetachedTimeout bounds a manual publish (CreateListings) that keeps
	// running after the HTTP client gave up: a product with dozens of listings
	// (e.g. republishing those MercadoLibre closed) takes longer than a browser
	// or proxy waits.
	publishDetachedTimeout = 20 * time.Minute
	// bookkeepingTimeout bounds writes of last_error / listing events, which
	// must survive a cancelled request context.
	bookkeepingTimeout = 10 * time.Second
)

// bookkeepingContext returns a context that keeps ctx's values but is not
// cancelled with it, so a failure can still be recorded after the request that
// triggered it was cancelled (client disconnect, proxy timeout).
func bookkeepingContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
}

// maxCompatibilitiesPerSKU bounds how many vehicle compatibilities are
// fanned out into listings for a single SKU in one call.
const maxCompatibilitiesPerSKU = 500

// nissanBrandID is ecom_brands.id for "Nissan" in this deployment's seed data
// — hardcoded rather than resolved by name/code, mirroring application/sync's
// identically-named constant. It is the one exception to per-vehicle-fitment
// listing fan-out: a Nissan-branded product always publishes as a single
// general listing, even on a connection with allows_multiple_listings=true
// (see publishReady).
const nissanBrandID int64 = 1

// maxSuccessionChainNodes bounds how many part numbers resolveSuccessionChain
// will visit walking ecom_part_number_supersessions (both directions) from a
// starting product, guarding against a corrupted/cyclic chain in the data.
const maxSuccessionChainNodes = 50

// ClosedForRepublishMessage marca en la bitácora los cierres que hace este
// sistema, para no atribuirlos al marketplace.
const ClosedForRepublishMessage = "cerrado para republicar con otra categoría"

// MarketplaceOutOfStockPauseMessage marca en la bitácora una pausa por falta de
// stock que aplicó el marketplace: la fila queda sin paused_reason y con esto se
// distingue de otras pausas.
const MarketplaceOutOfStockPauseMessage = "pausado por el marketplace: sin stock"

// ReasonNoStock es el mensaje con el que queda en la bitácora un producto que no
// se publica por falta de stock. No es una falla: las notificaciones lo ignoran.
const ReasonNoStock = "product has no available stock"

const (
	reasonNoStock = ReasonNoStock
	reasonNoImage = "product has no cover image (ecom_product_images row with is_first=true)"
)

// channelProductMapStatusClosed mirrors ecom_channel_product_map.status'
// "closed" enum value (see application/sync's mercadoLibreMapStatusClosed —
// duplicated here rather than imported, since sync itself imports this
// package to implement Publisher and importing it back would cycle) —
// stamped on a listing MercadoLibre reports as permanently dead (e.g.
// "under_review" with sub_status "forbidden") that will never recover
// through a normal refresh. publishOne treats a row in this status as if it
// didn't exist, so CreateListings can create a fresh listing for it instead
// of skipping forever.
const channelProductMapStatusClosed = "closed"

var (
	ErrEmptyChannelListingsInput = errors.New("connectionId and at least one sku are required")
	ErrInvalidChannelConnection  = errors.New("invalid connectionId")
	ErrNoPublisherForChannel     = errors.New("no listing publisher registered for this connection's channel")
	ErrNoRefresherForChannel     = errors.New("no listing refresher registered for this connection's channel")
	ErrNoFullRefresherForChannel = errors.New("no full resync refresher registered for this connection's channel")

	ErrNoCompatibilitiesSyncerForChannel = errors.New("this connection's channel does not support syncing vehicle compatibilities")
	ErrNoCloserForChannel                = errors.New("no listing closer registered for this connection's channel")
	ErrInvalidProductID                  = errors.New("invalid productId")
	// ErrChannelListingsNotReady is returned by PublishQueuedProduct, wrapped
	// with reasonNoStock, when the product has lost its stock between being
	// enqueued and being processed.
	ErrChannelListingsNotReady = errors.New("product still not ready to publish")
)

// Publisher is implemented by each marketplace-specific sync service
// (MercadoLibre, Odoo today; others later, duck-typed — no import of this
// package is needed on their side). Publish always creates a brand-new
// external listing titled title for product, against vehicleFitmentID (nil
// for a general listing with no vehicle compatibility), and records it in
// ecom_channel_product_map. imageSourceProductID is which product's images to
// list under (see resolveImageSource): equal to product.ID unless product has
// no cover image of its own and a product connected to it through
// ecom_part_number_supersessions does. officialStoreID is passed through
// as-is (nil included) to channels that support it — MercadoLibre — and
// ignored by ones that don't (Odoo). missingRequiredAttributes/
// missingOptionalAttributes report, on success, any channel-tracked attribute
// (MercadoLibre's ecom_channel_attributes slots today — see
// channel_attribute_values.Service.ProvisionCategoryAttributes) the product
// had no value for at publish time, split by whether the channel marks that
// attribute mandatory (is_required) or merely available to improve listing
// quality; a channel that doesn't track this (Odoo) always returns nil for
// both. Callers are responsible for checking whether a listing already
// exists before calling Publish — it never checks itself and never falls
// back to an update.
type Publisher interface {
	Publish(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, title string, vehicleFitmentID *int64, imageSourceProductID int64, officialStoreID *int64) (externalID string, missingRequiredAttributes []string, missingOptionalAttributes []string, err error)
}

// Refresher is implemented by each marketplace-specific sync service
// (MercadoLibre, Odoo today — the same struct that implements Publisher, duck-
// typed the same way). Refresh pushes product's current price/stock (plus
// whatever else that channel wants kept in lockstep on every push — e.g.
// MercadoLibre's category, Odoo's normalized name) to listing's already-
// published external id, but only actually calls out to the marketplace when
// something changed; it reports back whether it did (changed) so
// RefreshListings can tell a real update apart from a no-op skip.
type Refresher interface {
	Refresh(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (changed bool, err error)
}

// StatusSyncer is optionally implemented by a channel's registered Refresher
// (duck-typed, same as Publisher/Refresher — no import cycle) to pull each
// listing's live status/category from the marketplace before RefreshListings
// walks ecom_channel_product_map, so the price/stock push that follows sees
// up-to-date state and correctly leaves alone a listing the marketplace
// itself has since put under review/paused (see Refresh
// on the MercadoLibre side, and
// MercadoLibreProductSyncService.RefreshChannelProductMapStatusAndCategory,
// the only implementation of this today). A channel with nothing equivalent
// (Odoo) simply doesn't implement it, so RefreshListings skips the step for
// it.
type StatusSyncer interface {
	SyncListingStatus(ctx context.Context, connectionID int64) error
}

// FullRefresher is optionally implemented by a channel's registered
// Refresher (duck-typed, same as Publisher/Refresher/StatusSyncer — no import
// cycle) to push, on explicit user request (see ResyncProductListings), every
// field that channel allows changing on an already-published listing — not
// just price/stock. Unlike Refresh, Resync is never gated on "did price/stock
// actually change" — it always calls out when invoked. What counts as
// "mutable" is channel-specific: MercadoLibre resends attributes/description/
// pictures but never family_name (title) or category_id, which MercadoLibre
// rejects changing after creation; Odoo resends title/category/description/
// attributes/images, all of which it allows changing freely.
type FullRefresher interface {
	Resync(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error)
}

// PriceStockResyncer is optionally implemented by a FullRefresher whose bulk
// resync (see ResyncPublishedPriceStock) must only push price and stock
// (MercadoLibre today). Like Resync, it is not gated on a detected change.
type PriceStockResyncer interface {
	ResyncPriceStock(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error)
}

// StockPusher is implemented by a channel's registered Refresher to push price
// and stock of one listing right away, without the changed-since-last-sync
// gate (ADR 0014).
type StockPusher interface {
	PushStock(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error)
}

// PushProductStock sends price and stock to every listing of productID on
// connectionID. One listing failing doesn't stop the others.
func (s *Service) PushProductStock(ctx context.Context, productID, connectionID int64) (*RefreshListingsResult, error) {
	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}
	channel, err := s.channelRepository.FindByID(ctx, connection.ChannelID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel %d: %w", connection.ChannelID, err)
	}
	pusher, ok := s.refreshers[normalizeChannelCode(channel.Code)].(StockPusher)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoRefresherForChannel, channel.Code)
	}
	listings, err := s.channelProductMapRepository.FindAllByProductAndConnection(ctx, productID, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for product %d, connection %d: %w", productID, connectionID, err)
	}
	results := make([]RefreshOutcome, 0, len(listings))
	for i := range listings {
		if listings[i].Status == "closed" {
			continue
		}
		results = append(results, s.resyncOne(ctx, pusher.PushStock, stockHoldDetail, &listings[i]))
	}
	return &RefreshListingsResult{Results: results}, nil
}

// resyncFunc is the per-listing push resyncOne runs.
type resyncFunc func(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error)

const (
	resyncFullDetail       = "resincronización completa"
	resyncPriceStockDetail = "resincronización de precio y stock"
	stockHoldDetail        = "stock actualizado por ventas sin entregar"
)

// CompatibilitiesSyncer is optionally implemented by the same service that
// implements FullRefresher (MercadoLibre today) to report only the product's
// vehicle compatibilities to an already-published listing, without touching
// price, stock, attributes, description or pictures — and regardless of the
// listing being paused. message describes the result for the user (how many
// were reported, or why nothing was); updated is true only when new
// compatibilities were accepted by the marketplace.
type CompatibilitiesSyncer interface {
	SyncCompatibilities(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (updated bool, message string, err error)
}

// Closer is implemented by marketplace sync services that can end a
// published listing for good (MercadoLibre today, duck-typed like Publisher/
// Refresher). CloseListing closes listing on the marketplace and leaves its
// ecom_channel_product_map row at status 'closed', which publishOne treats as
// "no listing" so the next publish creates a fresh one.
type Closer interface {
	CloseListing(ctx context.Context, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) error
}

// ListingOutcome reports what happened for one (sku, vehicleFitmentId)
// combination. A batch never fails wholesale on one bad entry.
type ListingOutcome struct {
	SKU              string `json:"sku"`
	VehicleFitmentID *int64 `json:"vehicleFitmentId,omitempty"`
	Title            string `json:"title,omitempty"`
	Success          bool   `json:"success"`
	Skipped          bool   `json:"skipped,omitempty"`
	ExternalID       string `json:"externalId,omitempty"`
	// MissingRequiredAttributes lists the marketplace-required attribute
	// external keys (MercadoLibre's ecom_channel_attributes slots with
	// is_required=true) the product had no value for at publish time. The
	// listing is still created — the marketplace itself decides whether to
	// reject it for a missing mandatory attribute — this is purely
	// informational, so the caller knows exactly which ones to fill in (e.g.
	// via /api/marketplaces/mercadolibre/product-attributes) and retry.
	MissingRequiredAttributes []string `json:"missingRequiredAttributes,omitempty"`
	// MissingOptionalAttributes is the same, for attributes the channel
	// exposes but doesn't require (is_required=false) — filling these in
	// doesn't unblock anything, it only improves the listing's exposure/
	// completeness on the marketplace.
	MissingOptionalAttributes []string `json:"missingOptionalAttributes,omitempty"`
	Error                     string   `json:"error,omitempty"`
	// MarketplaceExchange is set when the marketplace rejected a request: what
	// was sent and what it answered, to forward to the marketplace's support.
	MarketplaceExchange *MarketplaceExchange `json:"marketplaceExchange,omitempty"`
}

// MarketplaceExchange is one rejected marketplace request, verbatim.
type MarketplaceExchange struct {
	Method     string `json:"method"`
	URL        string `json:"url"`
	StatusCode int    `json:"statusCode"`
	Request    string `json:"request"`
	Response   string `json:"response"`
	// RequestID is the marketplace's id for the call; empty if it sent none.
	RequestID  string    `json:"requestId"`
	OccurredAt time.Time `json:"occurredAt"`
}

// marketplaceExchangeFrom returns the rejected request carried by err, or nil
// when the failure didn't come from a marketplace rejecting one.
func marketplaceExchangeFrom(err error) *MarketplaceExchange {
	var rejected interface {
		error
		RejectedRequest() (method, url string, statusCode int, request, response string)
		RequestTrace() (requestID string, occurredAt time.Time)
	}
	if !errors.As(err, &rejected) {
		return nil
	}
	exchange := &MarketplaceExchange{}
	exchange.Method, exchange.URL, exchange.StatusCode, exchange.Request, exchange.Response = rejected.RejectedRequest()
	exchange.RequestID, exchange.OccurredAt = rejected.RequestTrace()
	return exchange
}

type CreateListingsInput struct {
	ConnectionID int64
	SKUs         []string
	// OfficialStoreID is forwarded to every Publisher.Publish call in this
	// batch — nil (the default) publishes with no official store assigned;
	// a value assigns every created listing to that store. Channels that
	// don't support the concept (Odoo) ignore it.
	OfficialStoreID *int64
}

type CreateListingsResult struct {
	Results []ListingOutcome `json:"results"`
}

// Service resolves a connection's channel and dispatches to the Publisher
// registered for it. Register additional marketplaces by calling Register
// with their ecom_channels.code — the batch/dispatch logic never changes.
type Service struct {
	// stockAvailability puede ser nil: se usa la existencia tal cual.
	stockAvailability domain.StockAvailability
	db                                    *sql.DB
	productRepository                     *mysqlInfra.ProductRepository
	productImagesRepository               *mysqlInfra.ProductImagesRepository
	productStockRepository                *mysqlInfra.ProductStockRepository
	brandsRepository                      *mysqlInfra.BrandsRepository
	channelRepository                     *mysqlInfra.ChannelRepository
	channelConnectionRepository           *mysqlInfra.ChannelConnectionRepository
	channelProductMapRepository           *mysqlInfra.ChannelProductMapRepository
	productVehicleCompatibilityRepository *mysqlInfra.ProductVehicleCompatibilityRepository
	vehicleFitmentsRepository             *mysqlInfra.VehicleFitmentsRepository
	partNumberSupersessionsRepository     *mysqlInfra.PartNumberSupersessionsRepository
	listingEventsRepository               *mysqlInfra.ChannelListingEventsRepository
	publishers                            map[string]Publisher
	refreshers                            map[string]Refresher
	fullRefreshers                        map[string]FullRefresher
	closers                               map[string]Closer
}

func NewService(
	db *sql.DB,
	productRepository *mysqlInfra.ProductRepository,
	productImagesRepository *mysqlInfra.ProductImagesRepository,
	productStockRepository *mysqlInfra.ProductStockRepository,
	brandsRepository *mysqlInfra.BrandsRepository,
	channelRepository *mysqlInfra.ChannelRepository,
	channelConnectionRepository *mysqlInfra.ChannelConnectionRepository,
	channelProductMapRepository *mysqlInfra.ChannelProductMapRepository,
	productVehicleCompatibilityRepository *mysqlInfra.ProductVehicleCompatibilityRepository,
	vehicleFitmentsRepository *mysqlInfra.VehicleFitmentsRepository,
	partNumberSupersessionsRepository *mysqlInfra.PartNumberSupersessionsRepository,
	listingEventsRepository *mysqlInfra.ChannelListingEventsRepository,
) *Service {
	return &Service{
		db:                                    db,
		productRepository:                     productRepository,
		productImagesRepository:               productImagesRepository,
		productStockRepository:                productStockRepository,
		brandsRepository:                      brandsRepository,
		channelRepository:                     channelRepository,
		channelConnectionRepository:           channelConnectionRepository,
		channelProductMapRepository:           channelProductMapRepository,
		productVehicleCompatibilityRepository: productVehicleCompatibilityRepository,
		vehicleFitmentsRepository:             vehicleFitmentsRepository,
		partNumberSupersessionsRepository:     partNumberSupersessionsRepository,
		listingEventsRepository:               listingEventsRepository,
		publishers:                            make(map[string]Publisher),
		refreshers:                            make(map[string]Refresher),
		fullRefreshers:                        make(map[string]FullRefresher),
		closers:                               make(map[string]Closer),
	}
}

// Register associates a Publisher with a channel code (ecom_channels.code,
// matched case-insensitively).
func (s *Service) Register(channelCode string, publisher Publisher) {
	s.publishers[normalizeChannelCode(channelCode)] = publisher
}

// RegisterRefresher associates a Refresher with a channel code
// (ecom_channels.code, matched case-insensitively) — separate from Register/
// Publisher since not every channel that can create listings necessarily
// supports refreshing them, though MercadoLibre and Odoo's sync services
// implement both today.
func (s *Service) RegisterRefresher(channelCode string, refresher Refresher) {
	s.refreshers[normalizeChannelCode(channelCode)] = refresher
}

// RegisterFullRefresher associates a FullRefresher with a channel code
// (ecom_channels.code, matched case-insensitively) — separate from
// RegisterRefresher since a plain price/stock refresh and a full resync are
// independent capabilities, even though MercadoLibre and Odoo's sync
// services implement both today.
func (s *Service) RegisterFullRefresher(channelCode string, fullRefresher FullRefresher) {
	s.fullRefreshers[normalizeChannelCode(channelCode)] = fullRefresher
}

// RegisterCloser associates a Closer with a channel code
// (ecom_channels.code, matched case-insensitively).
func (s *Service) RegisterCloser(channelCode string, closer Closer) {
	s.closers[normalizeChannelCode(channelCode)] = closer
}

// PublishZeroStockEligiblesInput is the body for the "publicar elegibles sin
// stock" button: only connectionId is required — the service queries
// ecom_products itself for every active product with a cover image, a
// price, a brand, a category, and zero on-hand stock that hasn't been listed
// yet on that connection, and feeds them into CreateListings. The actual
// pause/sale_ok=false stamping happens inside each channel's own sync
// service (sync_zero_stock_as_paused on the connection must be true for the
// stamping to kick in; the button itself doesn't check the flag, so an
// admin can still use it to force-publish eligible SKUs on a connection
// that chose not to auto-stamp pause them).
type PublishZeroStockEligiblesInput struct {
	ConnectionID int64
	// OfficialStoreID flows through to Publish exactly like CreateListings'
	// own OfficialStoreID.
	OfficialStoreID *int64
	// Limit caps how many eligible SKUs are picked up on this call. 0
	// (default) processes every eligible SKU; a positive value (e.g. 10 from
	// the dashboard's "probar con 10 artículos" button) short-cuts a dry
	// run before committing to the full backlog.
	Limit int
}

// PublishZeroStockEligibles resolves the connection's channel, looks up every
// SKU that qualifies (see ProductRepository.FindZeroStockEligibleForConnection),
// and delegates to CreateListings. The response mirrors CreateListings' own —
// one ListingOutcome per SKU — so the admin dashboard can show the exact
// counts and per-SKU errors. An empty eligible list is reported with
// ErrEmptyChannelListingsInput, so the UI can tell "no eligibles" from a
// bad connection id.
func (s *Service) PublishZeroStockEligibles(ctx context.Context, input PublishZeroStockEligiblesInput) (*CreateListingsResult, error) {
	if input.ConnectionID <= 0 {
		return nil, ErrEmptyChannelListingsInput
	}

	eligibles, err := s.productRepository.FindZeroStockEligibleForConnection(ctx, input.ConnectionID, input.Limit)
	if err != nil {
		return nil, fmt.Errorf("error loading zero-stock-eligible products for connection %d: %w", input.ConnectionID, err)
	}
	if len(eligibles) == 0 {
		return &CreateListingsResult{Results: []ListingOutcome{}}, nil
	}

	skus := make([]string, 0, len(eligibles))
	for _, p := range eligibles {
		if p.SKU == "" {
			continue
		}
		skus = append(skus, p.SKU)
	}
	if len(skus) == 0 {
		return &CreateListingsResult{Results: []ListingOutcome{}}, nil
	}

	return s.CreateListings(ctx, CreateListingsInput{
		ConnectionID:    input.ConnectionID,
		SKUs:            skus,
		OfficialStoreID: input.OfficialStoreID,
	})
}

// CreateListings cleans input.SKUs (trims/strips whitespace, drops
// duplicates and blanks), resolves input.ConnectionID's channel, and creates
// one new listing per SKU — or, on a connection with
// allows_multiple_listings=true, one new listing per vehicle compatibility
// the product has, titled "<product name> <vehicle brand> <model>
// <yearStart>-<yearEnd>". Products with no vehicle compatibility at all
// (apparel, accessories — anything not tied to a specific vehicle) always
// get a single listing titled "<product name> <product brand>", even on a
// connection that allows multiple listings. Every SKU is required to have a
// usable cover image (its own, or borrowed from another product in its
// succession chain — see resolveImageSource) before it is processed at all.
//
// Each cleaned SKU is expanded into its full succession chain (see
// resolveSuccessionChain) — every product connected to it through
// ecom_part_number_supersessions, in both directions — and every distinct
// product across every SKU's chain is processed independently: one SKU with
// no stock is reported as not-ready while another in the same chain that does
// have stock still gets published. On a connection that allows multiple
// listings, the vehicle compatibilities considered for each chain member are
// the union across the whole chain, not just that member's own (see
// pooledCompatibilityFitmentIDs), so a superseded/superseding sibling's
// compatibilities are picked up too. A product reached through more than one
// input SKU's chain (or explicitly listed twice) is only ever processed
// once.
func (s *Service) CreateListings(ctx context.Context, input CreateListingsInput) (*CreateListingsResult, error) {
	skus := cleanSKUs(input.SKUs)
	if input.ConnectionID <= 0 || len(skus) == 0 {
		return nil, ErrEmptyChannelListingsInput
	}

	// Publicar decenas de listings puede tardar más de lo que espera el navegador
	// o el proxy. Si se cancela el contexto de la petición a media tarea, la
	// publicación quedaría a medias, así que corre completa sobre un contexto
	// acotado y no cancelable por el cliente.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishDetachedTimeout)
	defer cancel()

	connection, publisher, err := s.resolveConnectionPublisher(ctx, input.ConnectionID)
	if err != nil {
		return nil, err
	}

	results := make([]ListingOutcome, 0, len(skus))
	processedProductIDs := make(map[int64]bool, len(skus))

	for _, sku := range skus {
		product, err := s.findProductBySKU(ctx, sku)
		if err != nil {
			if errors.Is(err, mysqlInfra.ErrProductNotFound) {
				results = append(results, ListingOutcome{SKU: sku, Error: "product not found for sku"})
				continue
			}
			results = append(results, ListingOutcome{SKU: sku, Error: fmt.Sprintf("error loading product: %v", err)})
			continue
		}
		if processedProductIDs[product.ID] {
			continue
		}

		chain, err := s.resolveSuccessionChain(ctx, product)
		if err != nil {
			results = append(results, ListingOutcome{SKU: sku, Error: fmt.Sprintf("error resolving succession chain: %v", err)})
			continue
		}

		for _, member := range chain {
			if processedProductIDs[member.ID] {
				continue
			}
			processedProductIDs[member.ID] = true
			results = append(results, s.processChainMember(ctx, publisher, connection, member, chain, input.OfficialStoreID)...)
		}
	}

	return &CreateListingsResult{Results: results}, nil
}

// PublishQueuedProduct publishes every listing for productID on connectionID —
// the entry point the marketplace consumer (internal/workers.MarketplaceWorker)
// calls for each 'listing' row ListingDiscoveryScheduler enqueued. It
// re-validates only stock live: everything else (price, cover image,
// category, brand) was checked when the row was enqueued and doesn't
// realistically change in the poll window; if it did, the publish call itself
// fails and the caller marks the row failed. When stock has dropped to 0 it
// returns ErrChannelListingsNotReady so the caller releases the *same* queue
// row back to pending instead of failing it. It resolves productID's
// succession chain the same way CreateListings does (so a cover image
// borrowed from a chain sibling and pooled compatibilities both apply), but
// only ever publishes productID itself, never fanning out to the rest of the
// chain.
func (s *Service) PublishQueuedProduct(ctx context.Context, productID, connectionID int64) (*CreateListingsResult, error) {
	product, err := s.productRepository.FindByID(ctx, productID)
	if err != nil {
		return nil, fmt.Errorf("error loading product %d: %w", productID, err)
	}

	connection, publisher, err := s.resolveConnectionPublisher(ctx, connectionID)
	if err != nil {
		return nil, err
	}

	availableStock, err := s.sumAvailableStock(ctx, product.ID, connection.ID)
	if err != nil {
		return nil, fmt.Errorf("error checking product stock: %w", err)
	}
	// Mirrors processChainMember's exceptions: a connection that asked for
	// zero-stock listings to be published paused, or a channel that lists
	// with zero inventory (Odoo), is allowed through here too.
	if availableStock <= 0 && !connection.SyncZeroStockAsPaused && !connection.PublishesWithZeroStock() {
		return nil, fmt.Errorf("%w: %s", ErrChannelListingsNotReady, reasonNoStock)
	}

	chain, err := s.resolveSuccessionChain(ctx, product)
	if err != nil {
		return nil, fmt.Errorf("error resolving succession chain for product %d: %w", product.ID, err)
	}

	// The cover image was verified at enqueue time; it isn't re-gated here.
	// resolveImageSource still runs to pick which product's images to list
	// under (its own, or a chain sibling's) — if somehow none has one now,
	// fall back to the product itself and let publisher.Publish fail, so the
	// row is marked failed rather than silently released.
	imageSourceProductID, hasImage, err := s.resolveImageSource(ctx, product, chain)
	if err != nil {
		return nil, fmt.Errorf("error checking product images: %w", err)
	}
	if !hasImage {
		imageSourceProductID = product.ID
	}

	// officialStoreID is always nil here: a queued publish has no access to an
	// original CreateListings request (there isn't one — the row came from the
	// discovery scan).
	return &CreateListingsResult{Results: s.publishReady(ctx, publisher, connection, product, chain, imageSourceProductID, nil)}, nil
}

// resolveConnectionPublisher loads connectionID, its channel, and the
// Publisher registered for that channel's code — shared by CreateListings
// and PublishQueuedProduct.
func (s *Service) resolveConnectionPublisher(ctx context.Context, connectionID int64) (*mysqlInfra.ChannelConnectionDTO, Publisher, error) {
	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrChannelConnectionNotFound) {
			return nil, nil, ErrInvalidChannelConnection
		}
		return nil, nil, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}

	channel, err := s.channelRepository.FindByID(ctx, connection.ChannelID)
	if err != nil {
		return nil, nil, fmt.Errorf("error loading channel %d: %w", connection.ChannelID, err)
	}

	publisher, ok := s.publishers[normalizeChannelCode(channel.Code)]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoPublisherForChannel, channel.Code)
	}

	return connection, publisher, nil
}

// RefreshListingsInput carries the connection whose already-published
// listings should be checked for a price/stock change and pushed if so.
type RefreshListingsInput struct {
	ConnectionID int64
}

// RefreshOutcome reports what happened for one ecom_channel_product_map row.
type RefreshOutcome struct {
	ProductID  int64  `json:"productId"`
	SKU        string `json:"sku,omitempty"`
	ExternalID string `json:"externalId,omitempty"`
	// Updated is true only when the refresher actually found a price/stock
	// change and pushed it; Skipped covers everything else that isn't an
	// Error (no change detected, no external id yet, or a status like
	// paused/under_review the refresher itself leaves alone).
	Updated bool   `json:"updated,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
	// Message is an optional human-readable detail (used by the
	// compatibilities-only sync to say how many were reported or why none).
	Message string `json:"message,omitempty"`
}

type RefreshListingsResult struct {
	Results []RefreshOutcome `json:"results"`
}

// RefreshListings first gives the connection's channel a chance to pull live
// status/category from the marketplace (see StatusSyncer — MercadoLibre only,
// today), then reads every ecom_channel_product_map row already recorded for
// input.ConnectionID and dispatches each one to the Refresher registered for
// that connection's channel (see RegisterRefresher). A row is left alone
// unless its refresher independently decides the product's price or stock
// actually changed since the row's last_synced_at — RefreshListings itself
// runs no diffing of its own, since what counts as "changed enough to call
// the marketplace" (and what else to bundle into that same call — attributes
// for MercadoLibre, name for Odoo) is channel-specific. One row failing
// doesn't stop the rest of the batch.
func (s *Service) RefreshListings(ctx context.Context, input RefreshListingsInput) (*RefreshListingsResult, error) {
	if input.ConnectionID <= 0 {
		return nil, ErrInvalidChannelConnection
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, input.ConnectionID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrChannelConnectionNotFound) {
			return nil, ErrInvalidChannelConnection
		}
		return nil, fmt.Errorf("error loading connection %d: %w", input.ConnectionID, err)
	}

	channel, err := s.channelRepository.FindByID(ctx, connection.ChannelID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel %d: %w", connection.ChannelID, err)
	}

	refresher, ok := s.refreshers[normalizeChannelCode(channel.Code)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoRefresherForChannel, channel.Code)
	}

	if syncer, ok := refresher.(StatusSyncer); ok {
		before, _ := s.channelProductMapRepository.FindAllByConnectionID(ctx, input.ConnectionID)
		if err := syncer.SyncListingStatus(ctx, input.ConnectionID); err != nil {
			return nil, fmt.Errorf("error syncing listing status for connection %d: %w", input.ConnectionID, err)
		}
		s.recordStatusSyncChanges(ctx, input.ConnectionID, before)
	}

	listings, err := s.channelProductMapRepository.FindAllByConnectionID(ctx, input.ConnectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for connection %d: %w", input.ConnectionID, err)
	}

	results := make([]RefreshOutcome, 0, len(listings))
	for i := range listings {
		results = append(results, s.refreshOne(ctx, refresher, &listings[i]))
	}

	return &RefreshListingsResult{Results: results}, nil
}

// refreshOne loads listing's product and delegates to refresher.Refresh —
// shared by every row RefreshListings processes so one bad row (product
// missing, refresher error) never stops the batch.
func (s *Service) refreshOne(ctx context.Context, refresher Refresher, listing *mysqlInfra.ChannelProductMapDTO) RefreshOutcome {
	outcome := RefreshOutcome{ProductID: listing.ProductID}

	externalID := ""
	if listing.ExternalID != nil {
		externalID = strings.TrimSpace(*listing.ExternalID)
	}
	if externalID == "" {
		outcome.Skipped = true
		return outcome
	}
	outcome.ExternalID = externalID

	product, err := s.productRepository.FindByID(ctx, listing.ProductID)
	if err != nil {
		outcome.Error = fmt.Sprintf("error loading product: %v", err)
		return outcome
	}
	outcome.SKU = product.SKU

	updated, err := refresher.Refresh(ctx, product, listing.ConnectionID, listing)
	if err != nil {
		outcome.Error = err.Error()
		s.recordListingFailure(ctx, listing, mysqlInfra.ListingEventRefresh, err)
		return outcome
	}
	if updated {
		s.recordListingChange(ctx, listing, mysqlInfra.ListingEventRefresh, "precio/stock actualizado")
	}

	outcome.Updated = updated
	outcome.Skipped = !updated
	return outcome
}

// ResyncListingsInput carries the (product, connection) pair whose
// already-published listings should get every mutable field pushed again —
// unlike RefreshListingsInput, this is scoped to a single product: it is
// driven by the "Resincronizar" button on that product's detail page, not a
// connection-wide batch job.
type ResyncListingsInput struct {
	ProductID    int64
	ConnectionID int64
	// OmitMissingCategory: if the product has no usable category on the
	// connection, push everything else and leave the category out (see
	// WithResyncOmitMissingCategory).
	OmitMissingCategory bool
}

// ResyncProductListings dispatches every ecom_channel_product_map row
// already recorded for (input.ProductID, input.ConnectionID) to the
// FullRefresher registered for that connection's channel (see
// RegisterFullRefresher), pushing every field that channel allows changing
// on an already-published listing — not just price/stock, and not gated on
// whether anything actually changed since the last sync (unlike
// RefreshListings). One row failing doesn't stop the rest of the batch.
func (s *Service) ResyncProductListings(ctx context.Context, input ResyncListingsInput) (*RefreshListingsResult, error) {
	return s.resyncProductListings(ctx, input, false)
}

// ResyncPublishedPriceStock is what the connection-wide bulk resync runs for
// each queued product: on channels whose refresher implements
// PriceStockResyncer only price and stock are pushed; every other channel gets
// the same full push as ResyncProductListings.
func (s *Service) ResyncPublishedPriceStock(ctx context.Context, input ResyncListingsInput) (*RefreshListingsResult, error) {
	return s.resyncProductListings(ctx, input, true)
}

func (s *Service) resyncProductListings(ctx context.Context, input ResyncListingsInput, bulk bool) (*RefreshListingsResult, error) {
	if input.ProductID <= 0 {
		return nil, ErrInvalidProductID
	}
	if input.ConnectionID <= 0 {
		return nil, ErrInvalidChannelConnection
	}

	// A resync can take minutes (Odoo replaces the photos), longer than a
	// browser or proxy waits. If the request context is cancelled mid-way, the
	// push would stop half-applied (e.g. photos deleted but not recreated), so
	// it runs to completion on a bounded, non-cancelled context instead.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resyncDetachedTimeout)
	defer cancel()
	if input.OmitMissingCategory {
		ctx = WithResyncOmitMissingCategory(ctx)
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, input.ConnectionID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrChannelConnectionNotFound) {
			return nil, ErrInvalidChannelConnection
		}
		return nil, fmt.Errorf("error loading connection %d: %w", input.ConnectionID, err)
	}

	channel, err := s.channelRepository.FindByID(ctx, connection.ChannelID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel %d: %w", connection.ChannelID, err)
	}

	fullRefresher, ok := s.fullRefreshers[normalizeChannelCode(channel.Code)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoFullRefresherForChannel, channel.Code)
	}

	listings, err := s.channelProductMapRepository.FindAllByProductAndConnection(ctx, input.ProductID, input.ConnectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for product %d, connection %d: %w", input.ProductID, input.ConnectionID, err)
	}

	push, detail := resyncFunc(fullRefresher.Resync), resyncFullDetail
	if priceStock, ok := fullRefresher.(PriceStockResyncer); ok && bulk {
		push, detail = priceStock.ResyncPriceStock, resyncPriceStockDetail
	}

	results := make([]RefreshOutcome, 0, len(listings))
	for i := range listings {
		results = append(results, s.resyncOne(ctx, push, detail, &listings[i]))
	}

	return &RefreshListingsResult{Results: results}, nil
}

// resyncOne loads listing's product and delegates to push —
// shared by every row resyncProductListings processes so one bad row
// (product missing, refresher error) never stops the batch. Mirrors
// refreshOne exactly, aside from calling push instead of Refresh; whether a
// given listing status (paused/under_review/closed) is worth calling out for
// at all is left to each channel's own Resync implementation, same as Refresh.
func (s *Service) resyncOne(ctx context.Context, push resyncFunc, detail string, listing *mysqlInfra.ChannelProductMapDTO) RefreshOutcome {
	outcome := RefreshOutcome{ProductID: listing.ProductID}

	externalID := ""
	if listing.ExternalID != nil {
		externalID = strings.TrimSpace(*listing.ExternalID)
	}
	if externalID == "" {
		outcome.Skipped = true
		return outcome
	}
	outcome.ExternalID = externalID

	product, err := s.productRepository.FindByID(ctx, listing.ProductID)
	if err != nil {
		outcome.Error = fmt.Sprintf("error loading product: %v", err)
		return outcome
	}
	outcome.SKU = product.SKU

	updated, err := push(ctx, product, listing.ConnectionID, listing)
	if err != nil {
		// A channel can leave a product alone on purpose and say why (not an error).
		var skip interface{ ResyncSkipReason() string }
		if errors.As(err, &skip) {
			outcome.Skipped = true
			outcome.Message = skip.ResyncSkipReason()
			return outcome
		}
		outcome.Error = err.Error()
		s.recordListingFailure(ctx, listing, mysqlInfra.ListingEventResync, err)
		return outcome
	}
	if updated {
		s.recordListingChange(ctx, listing, mysqlInfra.ListingEventResync, detail)
	}

	outcome.Updated = updated
	outcome.Skipped = !updated
	return outcome
}

// SyncProductCompatibilities reports only the vehicle compatibilities of
// (input.ProductID, input.ConnectionID) to every non-closed listing already
// recorded for that pair, via the channel's CompatibilitiesSyncer. One row
// failing doesn't stop the rest of the batch.
func (s *Service) SyncProductCompatibilities(ctx context.Context, input ResyncListingsInput) (*RefreshListingsResult, error) {
	if input.ProductID <= 0 {
		return nil, ErrInvalidProductID
	}
	if input.ConnectionID <= 0 {
		return nil, ErrInvalidChannelConnection
	}

	syncer, err := s.resolveCompatibilitiesSyncer(ctx, input.ConnectionID)
	if err != nil {
		return nil, err
	}

	product, err := s.productRepository.FindByID(ctx, input.ProductID)
	if err != nil {
		return nil, fmt.Errorf("error loading product %d: %w", input.ProductID, err)
	}

	listings, err := s.channelProductMapRepository.FindAllByProductAndConnection(ctx, input.ProductID, input.ConnectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for product %d, connection %d: %w", input.ProductID, input.ConnectionID, err)
	}

	results := make([]RefreshOutcome, 0, len(listings))
	for i := range listings {
		listing := &listings[i]
		outcome := RefreshOutcome{ProductID: listing.ProductID, SKU: product.SKU}
		if listing.ExternalID != nil {
			outcome.ExternalID = strings.TrimSpace(*listing.ExternalID)
		}
		if outcome.ExternalID == "" {
			outcome.Skipped = true
			outcome.Message = "la publicación todavía no tiene id externo"
			results = append(results, outcome)
			continue
		}

		updated, message, err := syncer.SyncCompatibilities(ctx, product, listing.ConnectionID, listing)
		if err != nil {
			outcome.Error = err.Error()
			s.recordListingFailure(ctx, listing, mysqlInfra.ListingEventResync, err)
		} else {
			if updated {
				s.recordListingChange(ctx, listing, mysqlInfra.ListingEventResync, "compatibilidades sincronizadas")
			}
			outcome.Updated = updated
			outcome.Skipped = !updated
			outcome.Message = message
		}
		results = append(results, outcome)
	}

	return &RefreshListingsResult{Results: results}, nil
}

// CloseListingsInput names the rows (ids of ecom_channel_product_map) of
// (ProductID, ConnectionID) to close — used by the product's Sincronización
// view when the external category was changed and the old listings must be
// replaced by new ones.
type CloseListingsInput struct {
	ProductID    int64
	ConnectionID int64
	ListingIDs   []int64
}

// CloseOutcome reports what happened for one requested listing. Closed is
// true when the row ended up 'closed' (including one that already was);
// Error carries the failure otherwise and leaves the row as it was.
type CloseOutcome struct {
	ListingID  int64  `json:"listingId"`
	ExternalID string `json:"externalId,omitempty"`
	Closed     bool   `json:"closed"`
	Error      string `json:"error,omitempty"`
}

type CloseListingsResult struct {
	Results []CloseOutcome `json:"results"`
}

// CloseProductListings closes, on the marketplace, the requested listings of
// (product, connection) — but only those in status paused, under_review or
// closed (an active/synced listing is never closed from here; it is reported
// as an error). A row already closed needs no marketplace call. One failure
// doesn't stop the rest.
func (s *Service) CloseProductListings(ctx context.Context, input CloseListingsInput) (*CloseListingsResult, error) {
	if input.ProductID <= 0 {
		return nil, ErrInvalidProductID
	}
	if input.ConnectionID <= 0 {
		return nil, ErrInvalidChannelConnection
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, input.ConnectionID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrChannelConnectionNotFound) {
			return nil, ErrInvalidChannelConnection
		}
		return nil, fmt.Errorf("error loading connection %d: %w", input.ConnectionID, err)
	}

	channel, err := s.channelRepository.FindByID(ctx, connection.ChannelID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel %d: %w", connection.ChannelID, err)
	}

	closer, ok := s.closers[normalizeChannelCode(channel.Code)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoCloserForChannel, channel.Code)
	}

	listings, err := s.channelProductMapRepository.FindAllByProductAndConnection(ctx, input.ProductID, input.ConnectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for product %d, connection %d: %w", input.ProductID, input.ConnectionID, err)
	}

	byID := make(map[int64]*mysqlInfra.ChannelProductMapDTO, len(listings))
	for i := range listings {
		byID[listings[i].ID] = &listings[i]
	}

	results := make([]CloseOutcome, 0, len(input.ListingIDs))
	for _, id := range input.ListingIDs {
		outcome := CloseOutcome{ListingID: id}
		listing, found := byID[id]
		if !found {
			outcome.Error = "listing not found for this product and connection"
			results = append(results, outcome)
			continue
		}
		outcome.ExternalID = derefStr(listing.ExternalID)

		switch listing.Status {
		case channelProductMapStatusClosed:
			outcome.Closed = true
		case "paused", "under_review":
			if outcome.ExternalID == "" {
				outcome.Error = "listing has no external id"
				break
			}
			if err := closer.CloseListing(ctx, input.ConnectionID, listing); err != nil {
				outcome.Error = err.Error()
				s.recordListingFailure(ctx, listing, mysqlInfra.ListingEventStatusSync, err)
				break
			}
			outcome.Closed = true
			s.recordEvent(ctx, mysqlInfra.RecordListingEventInput{
				ProductID: listing.ProductID, ConnectionID: listing.ConnectionID, VehicleFitmentID: listing.VehicleFitmentID,
				ChannelProductMapID: &listing.ID, ExternalID: outcome.ExternalID,
				Action: mysqlInfra.ListingEventStatusSync, Outcome: mysqlInfra.ListingEventSuccess,
				StatusBefore: listing.Status, StatusAfter: channelProductMapStatusClosed,
				Message: ClosedForRepublishMessage,
			})
		default:
			outcome.Error = fmt.Sprintf("only paused, under_review or closed listings can be closed (status is %q)", listing.Status)
		}
		results = append(results, outcome)
	}

	return &CloseListingsResult{Results: results}, nil
}

// resolveSuccessionChain returns product and every other product connected
// to it through ecom_part_number_supersessions, walking the chain in both
// directions (a part product itself superseded, and any part superseding
// product) breadth-first until no further link is found or
// maxSuccessionChainNodes distinct part numbers have been visited — a guard
// against a corrupted/cyclic chain in the data, not an expected limit in
// practice. A visited part number with no ecom_products row yet (still
// unresolved — see ecom_part_number_supersessions.old_product_id/
// new_product_id) is skipped rather than stopping the walk: the string chain
// in ecom_part_number_supersessions doesn't require every link to already
// have a product. The returned slice always has product itself as its first
// element.
func (s *Service) resolveSuccessionChain(ctx context.Context, product *mysqlInfra.ProductDTO) ([]*mysqlInfra.ProductDTO, error) {
	visited := map[string]bool{product.PartNumber: true}
	queue := []string{product.PartNumber}
	chain := []*mysqlInfra.ProductDTO{product}

	for len(queue) > 0 && len(visited) < maxSuccessionChainNodes {
		current := queue[0]
		queue = queue[1:]

		var linkedPartNumbers []string

		forward, err := s.partNumberSupersessionsRepository.FindByOldPartNumber(ctx, product.SourceID, current)
		if err != nil && !errors.Is(err, mysqlInfra.ErrPartNumberSupersessionNotFound) {
			return nil, fmt.Errorf("error looking up successor for part number %s: %w", current, err)
		}
		if forward != nil {
			linkedPartNumbers = append(linkedPartNumbers, forward.NewPartNumber)
		}

		backward, err := s.partNumberSupersessionsRepository.FindByNewPartNumber(ctx, product.SourceID, current)
		if err != nil {
			return nil, fmt.Errorf("error looking up predecessors for part number %s: %w", current, err)
		}
		for _, row := range backward {
			linkedPartNumbers = append(linkedPartNumbers, row.OldPartNumber)
		}

		for _, partNumber := range linkedPartNumbers {
			if visited[partNumber] {
				continue
			}
			visited[partNumber] = true
			queue = append(queue, partNumber)

			// ecom_products no tiene unique key sobre (source_id, part_number) — más de un
			// producto puede compartir el mismo part_number dentro del source, y todos
			// cuentan como miembros de esta cadena de sucesión (a diferencia de
			// FindBySourceAndPartNumber, que solo devolvería uno arbitrario).
			members, err := s.productRepository.FindAllBySourceAndPartNumber(ctx, product.SourceID, partNumber)
			if err != nil {
				return nil, fmt.Errorf("error loading products for part number %s: %w", partNumber, err)
			}
			for i := range members {
				chain = append(chain, &members[i])
			}
		}
	}

	return chain, nil
}

// resolveImageSource decides which product's images member's listing should
// use: member's own, if it already has a cover image (ecom_product_images
// row with is_first=true); otherwise the first other product in chain (its
// succession chain) that has one, in chain order. hasImage is false only
// when neither member nor any of its chain siblings has a cover image, in
// which case imageSourceProductID is meaningless and must not be used.
func (s *Service) resolveImageSource(ctx context.Context, member *mysqlInfra.ProductDTO, chain []*mysqlInfra.ProductDTO) (imageSourceProductID int64, hasImage bool, err error) {
	ownCover, err := s.hasCoverImage(ctx, member.ID)
	if err != nil {
		return 0, false, err
	}
	if ownCover {
		return member.ID, true, nil
	}

	for _, sibling := range chain {
		if sibling.ID == member.ID {
			continue
		}
		siblingCover, err := s.hasCoverImage(ctx, sibling.ID)
		if err != nil {
			return 0, false, err
		}
		if siblingCover {
			return sibling.ID, true, nil
		}
	}

	return 0, false, nil
}

// processChainMember validates member (has stock, has a usable cover image —
// its own or borrowed from another product in chain, see resolveImageSource)
// and fans it out into one or more listing outcomes per the multi-listing/
// compatibility rules described on CreateListings. A product with no available
// stock, or with no usable cover image anywhere in chain, is not published —
// the outcome just carries the reason in Error. It is not enqueued for retry:
// ListingDiscoveryScheduler picks the product up on its own once it is ready.
func (s *Service) processChainMember(ctx context.Context, publisher Publisher, connection *mysqlInfra.ChannelConnectionDTO, member *mysqlInfra.ProductDTO, chain []*mysqlInfra.ProductDTO, officialStoreID *int64) []ListingOutcome {
	availableStock, err := s.sumAvailableStock(ctx, member.ID, connection.ID)
	if err != nil {
		msg := fmt.Sprintf("error checking product stock: %v", err)
		log.Printf("channel_listings: publish sku=%s connection=%d skipped: %s", member.SKU, connection.ID, msg)
		return []ListingOutcome{{SKU: member.SKU, Error: msg}}
	}
	// A 0-stock product is normally skipped at publish time: there's nothing
	// a shopper could buy. The exception is a connection that opted into
	// sync_zero_stock_as_paused — those listings are published paused on
	// purpose and will reactivate themselves on Refresh when stock comes
	// back (see sync_mercadolibre_products.go / sync_odoo_products.go). Odoo
	// is the other exception: its listings are created with inventory 0 and
	// stay active (PublishesWithZeroStock).
	if availableStock <= 0 && !connection.SyncZeroStockAsPaused && !connection.PublishesWithZeroStock() {
		log.Printf("channel_listings: publish sku=%s connection=%d skipped: %s", member.SKU, connection.ID, reasonNoStock)
		s.recordPublishError(ctx, member.ID, connection.ID, nil, reasonNoStock)
		return []ListingOutcome{{SKU: member.SKU, Error: reasonNoStock}}
	}

	imageSourceProductID, hasImage, err := s.resolveImageSource(ctx, member, chain)
	if err != nil {
		msg := fmt.Sprintf("error checking product images: %v", err)
		log.Printf("channel_listings: publish sku=%s connection=%d skipped: %s", member.SKU, connection.ID, msg)
		s.recordPublishError(ctx, member.ID, connection.ID, nil, msg)
		return []ListingOutcome{{SKU: member.SKU, Error: msg}}
	}
	if !hasImage {
		log.Printf("channel_listings: publish sku=%s connection=%d skipped: %s", member.SKU, connection.ID, reasonNoImage)
		s.recordPublishError(ctx, member.ID, connection.ID, nil, reasonNoImage)
		return []ListingOutcome{{SKU: member.SKU, Error: reasonNoImage}}
	}

	return s.publishReady(ctx, publisher, connection, member, chain, imageSourceProductID, officialStoreID)
}

// publishReady builds and publishes every listing for product on
// connection, once stock and a usable cover image are already confirmed
// (product's own, or imageSourceProductID naming another product in chain —
// see resolveImageSource) — shared by processChainMember (first attempt,
// called right after its own gate checks pass) and PublishQueuedProduct
// (the marketplace consumer, once it has re-confirmed stock is still there).
// On a connection that allows multiple listings,
// the vehicle compatibilities considered are the union across every product
// in chain (see pooledCompatibilityFitmentIDs) — not just product's own — so
// a superseded/superseding sibling's compatibilities are picked up too: two
// vehicles on the old part plus one different vehicle on the new part means
// three listings for each of them, provided each individually clears the
// stock/image gate.
func (s *Service) publishReady(ctx context.Context, publisher Publisher, connection *mysqlInfra.ChannelConnectionDTO, product *mysqlInfra.ProductDTO, chain []*mysqlInfra.ProductDTO, imageSourceProductID int64, officialStoreID *int64) []ListingOutcome {
	if product.BrandID == nil {
		s.recordPublishError(ctx, product.ID, connection.ID, nil, "product has no brand")
		return []ListingOutcome{{SKU: product.SKU, Error: "product has no brand"}}
	}

	// Nissan is the one brand that never fans out into per-fitment listings:
	// even on an allows_multiple_listings connection it publishes as a single
	// general listing (see nissanBrandID).
	if !connection.AllowsMultipleListings || *product.BrandID == nissanBrandID {
		return []ListingOutcome{s.publishOne(ctx, publisher, product, connection.ID, generalListingTitle(product.Name), nil, imageSourceProductID, officialStoreID)}
	}

	fitmentIDs, err := s.pooledCompatibilityFitmentIDs(ctx, chain)
	if err != nil {
		msg := fmt.Sprintf("error loading vehicle compatibilities: %v", err)
		s.recordPublishError(ctx, product.ID, connection.ID, nil, msg)
		return []ListingOutcome{{SKU: product.SKU, Error: msg}}
	}

	if len(fitmentIDs) == 0 {
		return []ListingOutcome{s.publishOne(ctx, publisher, product, connection.ID, generalListingTitle(product.Name), nil, imageSourceProductID, officialStoreID)}
	}

	outcomes := make([]ListingOutcome, 0, len(fitmentIDs))
	for _, fitmentID := range fitmentIDs {
		fitmentID := fitmentID

		fitment, err := s.vehicleFitmentsRepository.FindByID(ctx, fitmentID)
		if err != nil {
			msg := fmt.Sprintf("error loading vehicle fitment %d: %v", fitmentID, err)
			s.recordPublishError(ctx, product.ID, connection.ID, &fitmentID, msg)
			outcomes = append(outcomes, ListingOutcome{SKU: product.SKU, VehicleFitmentID: &fitmentID, Error: msg})
			continue
		}

		fitmentBrand, err := s.brandsRepository.FindByID(ctx, fitment.BrandID)
		if err != nil {
			msg := fmt.Sprintf("error loading vehicle fitment brand %d: %v", fitment.BrandID, err)
			s.recordPublishError(ctx, product.ID, connection.ID, &fitmentID, msg)
			outcomes = append(outcomes, ListingOutcome{SKU: product.SKU, VehicleFitmentID: &fitmentID, Error: msg})
			continue
		}

		title := fitmentListingTitle(product.Name, fitmentBrand.Name, fitment)
		outcomes = append(outcomes, s.publishOne(ctx, publisher, product, connection.ID, title, &fitmentID, imageSourceProductID, officialStoreID))
	}

	return outcomes
}

// pooledCompatibilityFitmentIDs returns the union of vehicle_fitment_id
// across every product in chain, deduplicated, in first-seen (chain) order.
func (s *Service) pooledCompatibilityFitmentIDs(ctx context.Context, chain []*mysqlInfra.ProductDTO) ([]int64, error) {
	seen := make(map[int64]bool)
	fitmentIDs := make([]int64, 0)

	for _, member := range chain {
		compatibilities, err := s.productVehicleCompatibilityRepository.FindByProductID(ctx, member.ID, 0, maxCompatibilitiesPerSKU)
		if err != nil {
			return nil, err
		}
		for _, compatibility := range compatibilities.Compatibilities {
			if seen[compatibility.VehicleFitmentID] {
				continue
			}
			seen[compatibility.VehicleFitmentID] = true
			fitmentIDs = append(fitmentIDs, compatibility.VehicleFitmentID)
		}
	}

	return fitmentIDs, nil
}

// publishOne skips (product, connection, vehicleFitmentID) if it already has
// a row in ecom_channel_product_map — this flow only ever creates — and
// otherwise delegates to publisher.Publish. A failure is recorded on the
// outcome AND logged: unlike the MercadoLibre Upload path, this one carries
// errors back only in the JSON response, so without a log line a publish that
// failed (or whose client disconnected mid-call) leaves no server-side trace.
func (s *Service) publishOne(ctx context.Context, publisher Publisher, product *mysqlInfra.ProductDTO, connectionID int64, title string, vehicleFitmentID *int64, imageSourceProductID int64, officialStoreID *int64) ListingOutcome {
	outcome := ListingOutcome{SKU: product.SKU, VehicleFitmentID: vehicleFitmentID, Title: title}

	fitmentLabel := "general"
	if vehicleFitmentID != nil {
		fitmentLabel = fmt.Sprintf("fitment %d", *vehicleFitmentID)
	}

	existing, err := s.channelProductMapRepository.FindByProductConnectionAndFitment(ctx, product.ID, connectionID, vehicleFitmentID)
	if err != nil && !errors.Is(err, mysqlInfra.ErrChannelProductMapNotFound) {
		outcome.Error = fmt.Sprintf("error checking existing listing: %v", err)
		log.Printf("channel_listings: publish sku=%s connection=%d %s failed: %s", product.SKU, connectionID, fitmentLabel, outcome.Error)
		return outcome
	}
	if existing != nil && existing.Status != channelProductMapStatusClosed {
		outcome.Skipped = true
		if existing.ExternalID != nil {
			outcome.ExternalID = *existing.ExternalID
		}
		return outcome
	}

	statusBefore := ""
	if existing != nil {
		statusBefore = existing.Status
	}

	externalID, missingRequiredAttributes, missingOptionalAttributes, err := publisher.Publish(ctx, product, connectionID, title, vehicleFitmentID, imageSourceProductID, officialStoreID)
	if err != nil {
		outcome.Error = err.Error()
		outcome.MarketplaceExchange = marketplaceExchangeFrom(err)
		log.Printf("channel_listings: publish sku=%s connection=%d %s failed: %v", product.SKU, connectionID, fitmentLabel, err)
		s.recordEvent(ctx, mysqlInfra.RecordListingEventInput{
			ProductID: product.ID, ConnectionID: connectionID, VehicleFitmentID: vehicleFitmentID,
			Action: mysqlInfra.ListingEventPublish, Outcome: mysqlInfra.ListingEventError,
			StatusBefore: statusBefore, Message: err.Error(),
		})
		return outcome
	}
	log.Printf("channel_listings: publish sku=%s connection=%d %s ok, externalId=%s", product.SKU, connectionID, fitmentLabel, externalID)

	created, _ := s.channelProductMapRepository.FindByProductConnectionAndFitment(ctx, product.ID, connectionID, vehicleFitmentID)
	successEvent := mysqlInfra.RecordListingEventInput{
		ProductID: product.ID, ConnectionID: connectionID, VehicleFitmentID: vehicleFitmentID,
		ExternalID: externalID, Action: mysqlInfra.ListingEventPublish, Outcome: mysqlInfra.ListingEventSuccess,
		StatusBefore: statusBefore, Message: "publicado: " + title,
	}
	if created != nil {
		successEvent.ChannelProductMapID = &created.ID
		successEvent.StatusAfter = created.Status
		if created.Status == "paused" && derefStr(created.PausedReason) == "zero_stock" {
			successEvent.Message = "publicado pausado (sin stock): " + title
		}
	}
	if len(missingOptionalAttributes) > 0 {
		successEvent.Message += " · atributos opcionales faltantes: " + strings.Join(missingOptionalAttributes, ", ")
	}
	s.recordEvent(ctx, successEvent)

	outcome.Success = true
	outcome.ExternalID = externalID
	outcome.MissingRequiredAttributes = missingRequiredAttributes
	outcome.MissingOptionalAttributes = missingOptionalAttributes
	return outcome
}

// SetStockAvailability resta lo apartado por ventas sin entregar (ADR 0014).
// Llamar antes de atender peticiones.
func (s *Service) SetStockAvailability(availability domain.StockAvailability) {
	s.stockAvailability = availability
}

func (s *Service) sumAvailableStock(ctx context.Context, productID, connectionID int64) (int, error) {
	stocks, err := s.productStockRepository.FindByProductID(ctx, productID)
	if err != nil {
		return 0, err
	}

	total := 0
	for _, stock := range stocks {
		total += stock.AvailableQty
	}

	if s.stockAvailability != nil {
		return s.stockAvailability.Available(ctx, productID, connectionID, total)
	}
	return total, nil
}

func (s *Service) hasCoverImage(ctx context.Context, productID int64) (bool, error) {
	images, err := s.productImagesRepository.FindAllByProductID(ctx, productID)
	if err != nil {
		return false, err
	}
	for _, image := range images {
		if image.IsFirst {
			return true, nil
		}
	}
	return false, nil
}

// cleanSKUs strips every whitespace rune (not just leading/trailing) from
// each entry and drops blanks and duplicates, preserving first-seen order.
func cleanSKUs(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	cleaned := make([]string, 0, len(raw))
	for _, s := range raw {
		// Se conserva el SKU tal cual llegó (con sus espacios): puede haber dos
		// productos distintos cuyo SKU solo difiere por un espacio al final
		// ("MSB-0006666" vs "MSB-0006666 "). La normalización (quitar espacios)
		// solo se usa como respaldo en findProductBySKU.
		if stripSpaces(s) == "" || seen[s] {
			continue
		}
		seen[s] = true
		cleaned = append(cleaned, s)
	}
	return cleaned
}

func stripSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// findProductBySKU busca primero el SKU exacto y, si no existe, el SKU sin
// espacios (listas pegadas a mano con espacios de más).
func (s *Service) findProductBySKU(ctx context.Context, sku string) (*mysqlInfra.ProductDTO, error) {
	product, err := s.productRepository.FindBySKU(ctx, sku)
	if err == nil || !errors.Is(err, mysqlInfra.ErrProductNotFound) {
		return product, err
	}
	if stripped := stripSpaces(sku); stripped != sku {
		return s.productRepository.FindBySKU(ctx, stripped)
	}
	return product, err
}

// generalListingTitle is used both for connections that don't allow multiple
// listings and for products with no vehicle compatibility at all (apparel,
// accessories, ...). It deliberately doesn't append the product's own brand
// — sync_mercadolibre_products.go's createNewItem already does that exactly
// once when building family_name (query = listingName + " " + brand.Name);
// appending it here too used to duplicate it (e.g. "Taza negra Nissan
// Nissan").
func generalListingTitle(productName string) string {
	return strings.TrimSpace(productName)
}

// fitmentListingTitle is used per vehicle compatibility on a connection that
// allows multiple listings, where "brand" is the vehicle's brand (from
// ecom_vehicle_fitments), not the product's own brand.
func fitmentListingTitle(productName, vehicleBrandName string, fitment *mysqlInfra.VehicleFitmentDTO) string {
	yearRange := strconv.Itoa(fitment.YearStart)
	if fitment.YearEnd != nil {
		yearRange = fmt.Sprintf("%d-%d", fitment.YearStart, *fitment.YearEnd)
	}
	return strings.TrimSpace(fmt.Sprintf("%s %s %s %s", productName, vehicleBrandName, fitment.Model, yearRange))
}

func normalizeChannelCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// --- Bitácora de eventos (ecom_channel_listing_events) ---------------------
//
// Ningún fallo al escribir la bitácora interrumpe el flujo de publicación:
// se loguea y se sigue. La bitácora es append-only (ver la migración
// 2026-10-14_channel_listing_events.sql).

func (s *Service) recordEvent(ctx context.Context, in mysqlInfra.RecordListingEventInput) {
	if s.listingEventsRepository == nil {
		return
	}
	ctx, cancel := bookkeepingContext(ctx)
	defer cancel()
	if err := s.listingEventsRepository.Record(ctx, in); err != nil {
		log.Printf("channel_listings: no se pudo registrar evento %s/%s product=%d connection=%d: %v", in.Action, in.Outcome, in.ProductID, in.ConnectionID, err)
	}
}

func (s *Service) recordPublishError(ctx context.Context, productID, connectionID int64, vehicleFitmentID *int64, message string) {
	s.recordEvent(ctx, mysqlInfra.RecordListingEventInput{
		ProductID: productID, ConnectionID: connectionID, VehicleFitmentID: vehicleFitmentID,
		Action: mysqlInfra.ListingEventPublish, Outcome: mysqlInfra.ListingEventError, Message: message,
	})
}

// recordListingFailure logs a refresh/resync error and stamps it as the
// row's last_error (status untouched).
func (s *Service) recordListingFailure(ctx context.Context, listing *mysqlInfra.ChannelProductMapDTO, action string, err error) {
	log.Printf("channel_listings: %s falló product=%d connection=%d map=%d external=%s: %v", action, listing.ProductID, listing.ConnectionID, listing.ID, derefStr(listing.ExternalID), err)
	ctx, cancel := bookkeepingContext(ctx)
	defer cancel()
	if setErr := s.channelProductMapRepository.SetLastError(ctx, listing.ID, err.Error()); setErr != nil {
		log.Printf("channel_listings: no se pudo guardar last_error en map %d: %v", listing.ID, setErr)
	}
	s.recordEvent(ctx, mysqlInfra.RecordListingEventInput{
		ProductID: listing.ProductID, ConnectionID: listing.ConnectionID, VehicleFitmentID: listing.VehicleFitmentID,
		ChannelProductMapID: &listing.ID, ExternalID: derefStr(listing.ExternalID),
		Action: action, Outcome: mysqlInfra.ListingEventError, StatusBefore: listing.Status, StatusAfter: listing.Status,
		Message: err.Error(),
	})
}

// recordListingChange logs a successful refresh/resync. When the row's
// status changed in the process (zero-stock pause / reactivation) it is
// logged as pause/reactivate instead, so the history reads naturally.
func (s *Service) recordListingChange(ctx context.Context, listing *mysqlInfra.ChannelProductMapDTO, action, message string) {
	ctx, cancel := bookkeepingContext(ctx)
	defer cancel()
	after, err := s.channelProductMapRepository.FindByProductConnectionAndFitment(ctx, listing.ProductID, listing.ConnectionID, listing.VehicleFitmentID)
	statusAfter := listing.Status
	byMarketplace := false
	if err == nil && after != nil {
		statusAfter = after.Status
		byMarketplace = after.PausedReason == nil
	}
	switch {
	case statusAfter == "paused" && listing.Status != "paused":
		action = mysqlInfra.ListingEventPause
		message = "pausado: sin stock disponible"
		if byMarketplace {
			message = MarketplaceOutOfStockPauseMessage
		}
	case listing.Status == "paused" && statusAfter != "paused":
		action = mysqlInfra.ListingEventReactivate
		message = "reactivado: regresó el stock"
	}
	s.recordEvent(ctx, mysqlInfra.RecordListingEventInput{
		ProductID: listing.ProductID, ConnectionID: listing.ConnectionID, VehicleFitmentID: listing.VehicleFitmentID,
		ChannelProductMapID: &listing.ID, ExternalID: derefStr(listing.ExternalID),
		Action: action, Outcome: mysqlInfra.ListingEventSuccess, StatusBefore: listing.Status, StatusAfter: statusAfter,
		Message: message,
	})
}

// recordStatusSyncChanges diffs every row's status before/after the
// marketplace status pull and logs each change (e.g. MercadoLibre moved a
// listing to under_review, or someone paused it from MercadoLibre).
func (s *Service) recordStatusSyncChanges(ctx context.Context, connectionID int64, before []mysqlInfra.ChannelProductMapDTO) {
	if len(before) == 0 {
		return
	}
	after, err := s.channelProductMapRepository.FindAllByConnectionID(ctx, connectionID)
	if err != nil {
		return
	}
	prev := make(map[int64]string, len(before))
	for _, l := range before {
		prev[l.ID] = l.Status
	}
	for i := range after {
		l := &after[i]
		old, ok := prev[l.ID]
		if !ok || old == l.Status {
			continue
		}
		action := mysqlInfra.ListingEventStatusSync
		message := fmt.Sprintf("el marketplace cambió el estado: %s → %s", old, l.Status)
		// La sincronización de estado solo deja sin motivo las pausas por falta
		// de stock del propio marketplace.
		if l.Status == "paused" && l.PausedReason == nil {
			action, message = mysqlInfra.ListingEventPause, MarketplaceOutOfStockPauseMessage
		}
		s.recordEvent(ctx, mysqlInfra.RecordListingEventInput{
			ProductID: l.ProductID, ConnectionID: l.ConnectionID, VehicleFitmentID: l.VehicleFitmentID,
			ChannelProductMapID: &l.ID, ExternalID: derefStr(l.ExternalID),
			Action: action, Outcome: mysqlInfra.ListingEventSuccess,
			StatusBefore: old, StatusAfter: l.Status,
			Message: message,
		})
	}
}

// ListListingsView backs GET /api/channel-listings.
func (s *Service) ListListingsView(ctx context.Context, filter mysqlInfra.ListingViewFilter) (*mysqlInfra.PaginatedListingView, error) {
	if strings.TrimSpace(filter.ChannelCode) == "" {
		return nil, ErrNoPublisherForChannel
	}
	return s.listingEventsRepository.FindListingsView(ctx, filter)
}

// ListingHistory backs GET /api/channel-listings/history.
func (s *Service) ListingHistory(ctx context.Context, productID, connectionID int64, vehicleFitmentID *int64) ([]mysqlInfra.ListingEventDTO, error) {
	if productID <= 0 {
		return nil, ErrInvalidProductID
	}
	if connectionID <= 0 {
		return nil, ErrInvalidChannelConnection
	}
	return s.listingEventsRepository.FindByListing(ctx, productID, connectionID, vehicleFitmentID, 500)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
