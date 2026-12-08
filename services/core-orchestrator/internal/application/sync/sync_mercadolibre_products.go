package sync

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	channelAttributeValuesApp "core-orchestrator/internal/application/channel_attribute_values"
	pricingApp "core-orchestrator/internal/application/pricing"
	mercadoLibreInfra "core-orchestrator/internal/infrastructure/marketplace/mercadolibre"
	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// systemMercadoLibreSyncActorID is recorded as the actor for
// ecom_channel_product_map writes made by this flow, since MercadoLibre
// upload/update requests aren't threaded through an authenticated user
// today (mirrors sync_odoo_products.go's systemOdooSyncActorID).
const systemMercadoLibreSyncActorID int64 = 1

const (
	mercadoLibreItemCurrencyID       = "MXN" // marketplace channels always receive prices in MXN
	mercadoLibreItemCondition        = "new"
	mercadoLibreItemBuyingMode       = "buy_it_now"
	mercadoLibreItemListingTypeID    = "gold_pro"
	mercadoLibreItemConditionValue   = "2230284" // ITEM_CONDITION attribute value for "new"
	mercadoLibreItemPackageSide      = "10 cm"
	mercadoLibreItemPackageWeight    = "1000 g"
	mercadoLibreCategoryPredictLimit = 1

	// Raw MercadoLibre item statuses this package branches on. They show up
	// in ItemsHandler.GetItemsStatus responses and get folded into
	// ecom_channel_product_map's own status enum by foldMercadoLibreStatus.
	mercadoLibreStatusUnderReview = "under_review"
	mercadoLibreStatusPaused      = "paused"
	mercadoLibreStatusClosed      = "closed"
	mercadoLibreStatusInactive    = "inactive"

	// mercadoLibreSubStatusForbidden is a sub_status MercadoLibre reports
	// alongside status "under_review" for a listing that will never clear
	// review through the normal flow — per MercadoLibre's own docs, the only
	// valid next step for one of these is exclusion, not a status update to
	// "closed". foldMercadoLibreStatus treats it as closed locally (see
	// mercadoLibreMapStatusClosed) precisely because, from this app's
	// perspective, it's just as dead as a closed listing and should never be
	// retried.
	mercadoLibreSubStatusForbidden = "forbidden"

	// ecom_channel_product_map.status values. under_review and closed mean
	// "leave this listing alone on the next sync" (a paused one is still updated
	// while the product has stock and a price), but all are kept as distinct
	// values (rather than folding into one) so the map's status column mirrors
	// MercadoLibre's own vocabulary.
	mercadoLibreMapStatusSynced      = "synced"
	mercadoLibreMapStatusPaused      = "paused"
	mercadoLibreMapStatusUnderReview = "under_review"
	mercadoLibreMapStatusClosed      = "closed"
)

var (
	ErrEmptyMercadoLibreUpload = errors.New("at least one product is required")
	ErrEmptyMercadoLibreUpdate = errors.New("at least one sku is required")
	// errMissingRequiredMercadoLibreAttributes is returned by createNewItem
	// before it calls POST /items when the resolved category has required
	// custom attributes the product has no value for (or that couldn't be
	// provisioned). Wrapped with the attribute keys; callers surface it as the
	// listing outcome's error.
	errMissingRequiredMercadoLibreAttributes = errors.New("product is missing MercadoLibre-required attribute values")
)

// pausedReasonZeroStock is the ecom_channel_product_map.paused_reason value
// the refresher/upload paths stamp when they put a listing in 'paused' on
// their own because the connection has sync_zero_stock_as_paused=1 and qty
// is 0. It is also the only reason that lets a later refresh reactivate the
// listing automatically once qty > 0 — a listing paused for any other
// reason (user, nil) is never reactivated by this service.
const pausedReasonZeroStock = "zero_stock"

// UploadItemInput is one {sku, name, vehicleFitmentId} entry from the
// request: which local product to pull price/stock/images/brand from, the
// listing name to use instead of ecom_products.name, and — on connections
// where ecom_channel_connections.allows_multiple_listings is true — which
// vehicle compatibility this particular listing is for (nil for a general
// listing, e.g. a product with no vehicle compatibilities at all).
type UploadItemInput struct {
	SKU              string
	Name             string
	VehicleFitmentID *int64
}

type UploadInput struct {
	ConnectionID int64
	Products     []UploadItemInput
}

// UploadResultItem reports the outcome for a single (sku, name) pair. A
// batch never fails wholesale on one bad pair.
type UploadResultItem struct {
	SKU        string `json:"sku"`
	Name       string `json:"name"`
	Success    bool   `json:"success"`
	ExternalID string `json:"externalId,omitempty"`
	Error      string `json:"error,omitempty"`
}

type UploadResult struct {
	Results []UploadResultItem `json:"results"`
}

// MercadoLibreProductSyncService lists products as new items on
// MercadoLibre and keeps them in sync, recording every listing in
// ecom_channel_product_map. Whether a product may have more than one
// listing on a given connection is governed by that connection's
// allows_multiple_listings flag — Upload enforces it before ever calling
// out to MercadoLibre.
type MercadoLibreProductSyncService struct {
	// stockAvailability puede ser nil: se envía la existencia tal cual.
	stockAvailability domain.StockAvailability
	// moderationsHandler y usersHandler: motivo de los cierres (ADR 0012).
	moderationsHandler *mercadoLibreInfra.ModerationsHandler
	usersHandler       *mercadoLibreInfra.UsersHandler

	productRepository           *mysqlInfra.ProductRepository
	brandsRepository            *mysqlInfra.BrandsRepository
	productPricesRepository     *mysqlInfra.ProductPricesRepository
	productStockRepository      *mysqlInfra.ProductStockRepository
	productImagesRepository     *mysqlInfra.ProductImagesRepository
	productDimensionsRepository *mysqlInfra.ProductDimensionsRepository
	filesRepository             *mysqlInfra.FilesRepository
	currenciesRepository        *mysqlInfra.CurrenciesRepository
	channelConnectionRepository *mysqlInfra.ChannelConnectionRepository
	channelProductMapRepository *mysqlInfra.ChannelProductMapRepository
	// categorySelectionRepository resolves the per-connection category the
	// user picked in the "Sincronización" tab before this product had any
	// listing there (ADR 0005) — checked in resolveExternalCategoryID ahead
	// of the predictor. There is deliberately no ecom_channel_category_map
	// (local-category-level) fallback here anymore — see resolveExternalCategoryID.
	categorySelectionRepository *mysqlInfra.ChannelProductCategorySelectionRepository
	tokenService                *MercadoLibreTokenService
	categoryPredictorService    *MercadoLibreCategoryPredictorService
	itemsHandler                *mercadoLibreInfra.ItemsHandler
	formulaCalculator           *pricingApp.PricingFormulaCalculator
	effectivePriceResolver      *pricingApp.EffectivePriceResolver
	// channelAttributeValuesService/productAttributesRepository/
	// attributeOptionsRepository back resolveCustomAttributes: provisioning
	// the required-attribute slots for a listing's category and reading
	// whatever value the product already has for each one (see
	// resolveCustomAttributes's own doc comment).
	channelAttributeValuesService *channelAttributeValuesApp.Service
	productAttributesRepository   *mysqlInfra.ProductAttributesRepository
	attributeOptionsRepository    *mysqlInfra.AttributeOptionsRepository
	// compatibilityService pushes a product's ecom_product_vehicle_compatibility
	// rows to a listing right after it's created (createNewItem), so an
	// autopart listing starts life with its vehicle compatibilities already
	// reported instead of waiting for the daily CompatibilitiesFixScheduler to
	// catch the incomplete_compatibilities tag. nil-safe: a nil here disables
	// the at-creation push (the scheduler still covers it later).
	compatibilityService *MercadoLibreCompatibilityService
}

func NewMercadoLibreProductSyncService(
	productRepository *mysqlInfra.ProductRepository,
	brandsRepository *mysqlInfra.BrandsRepository,
	productPricesRepository *mysqlInfra.ProductPricesRepository,
	productStockRepository *mysqlInfra.ProductStockRepository,
	productImagesRepository *mysqlInfra.ProductImagesRepository,
	productDimensionsRepository *mysqlInfra.ProductDimensionsRepository,
	filesRepository *mysqlInfra.FilesRepository,
	currenciesRepository *mysqlInfra.CurrenciesRepository,
	channelConnectionRepository *mysqlInfra.ChannelConnectionRepository,
	channelProductMapRepository *mysqlInfra.ChannelProductMapRepository,
	categorySelectionRepository *mysqlInfra.ChannelProductCategorySelectionRepository,
	tokenService *MercadoLibreTokenService,
	categoryPredictorService *MercadoLibreCategoryPredictorService,
	rateLimiter *mercadoLibreInfra.RateLimiter,
	channelAttributeValuesService *channelAttributeValuesApp.Service,
	productAttributesRepository *mysqlInfra.ProductAttributesRepository,
	attributeOptionsRepository *mysqlInfra.AttributeOptionsRepository,
	formulaCalculator *pricingApp.PricingFormulaCalculator,
	effectivePriceResolver *pricingApp.EffectivePriceResolver,
	compatibilityService *MercadoLibreCompatibilityService,
) *MercadoLibreProductSyncService {
	client := mercadoLibreInfra.NewClient(nil, "", rateLimiter)

	return &MercadoLibreProductSyncService{
		moderationsHandler:            mercadoLibreInfra.NewModerationsHandler(client),
		usersHandler:                  mercadoLibreInfra.NewUsersHandler(client),
		productRepository:             productRepository,
		brandsRepository:              brandsRepository,
		productPricesRepository:       productPricesRepository,
		productStockRepository:        productStockRepository,
		productImagesRepository:       productImagesRepository,
		productDimensionsRepository:   productDimensionsRepository,
		filesRepository:               filesRepository,
		currenciesRepository:          currenciesRepository,
		channelConnectionRepository:   channelConnectionRepository,
		channelProductMapRepository:   channelProductMapRepository,
		categorySelectionRepository:   categorySelectionRepository,
		tokenService:                  tokenService,
		categoryPredictorService:      categoryPredictorService,
		itemsHandler:                  mercadoLibreInfra.NewItemsHandler(client),
		formulaCalculator:             formulaCalculator,
		effectivePriceResolver:        effectivePriceResolver,
		channelAttributeValuesService: channelAttributeValuesService,
		productAttributesRepository:   productAttributesRepository,
		attributeOptionsRepository:    attributeOptionsRepository,
		compatibilityService:          compatibilityService,
	}
}

// Upload lists each (sku, name, vehicleFitmentId) entry in input.Products as
// its own new item on the input.ConnectionID MercadoLibre connection. On a
// connection with allows_multiple_listings=false, an entry is rejected once
// the product already has any listing there; on a connection with
// allows_multiple_listings=true, an entry is rejected only if that exact
// vehicle fitment (or the general listing, for a nil VehicleFitmentID) is
// already listed — so the same sku can still appear more than once, one
// listing per compatibility.
func (s *MercadoLibreProductSyncService) Upload(ctx context.Context, input UploadInput) (*UploadResult, error) {
	if input.ConnectionID <= 0 || len(input.Products) == 0 {
		return nil, ErrEmptyMercadoLibreUpload
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, input.ConnectionID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrChannelConnectionNotFound) {
			return nil, ErrInvalidMercadoLibreConnection
		}
		return nil, fmt.Errorf("error loading connection %d: %w", input.ConnectionID, err)
	}

	log.Printf("mercadolibre upload: starting batch of %d product(s) for connection %d (allowsMultipleListings=%v)", len(input.Products), input.ConnectionID, connection.AllowsMultipleListings)

	// Fetched once for the whole batch and handed to every createNewItem below,
	// so listing N products doesn't re-pull MercadoLibre's site-wide
	// compatibility dump N times. Non-fatal: on failure createNewItem's compat
	// push falls back to fetching its own, and the listing is created anyway.
	var compatDump []mercadoLibreInfra.DomainDumpEntry
	if s.compatibilityService != nil {
		if dump, err := s.compatibilityService.DomainDump(ctx, input.ConnectionID); err != nil {
			log.Printf("mercadolibre upload: could not prefetch compatibility dump for connection %d: %v", input.ConnectionID, err)
		} else {
			compatDump = dump
		}
	}

	results := make([]UploadResultItem, 0, len(input.Products))

	for i, item := range input.Products {
		sku := strings.TrimSpace(item.SKU)
		name := strings.TrimSpace(item.Name)
		result := UploadResultItem{SKU: sku, Name: name}
		step := fmt.Sprintf("[%d/%d sku=%q name=%q]", i+1, len(input.Products), sku, name)

		log.Printf("mercadolibre upload: %s starting", step)

		if sku == "" {
			log.Printf("mercadolibre upload: %s skipped, sku is required", step)
			result.Error = "sku is required"
			results = append(results, result)
			continue
		}
		if name == "" {
			log.Printf("mercadolibre upload: %s skipped, name is required", step)
			result.Error = "name is required"
			results = append(results, result)
			continue
		}

		log.Printf("mercadolibre upload: %s looking up product by sku", step)
		product, err := s.productRepository.FindBySKU(ctx, sku)
		if err != nil {
			if errors.Is(err, mysqlInfra.ErrProductNotFound) {
				log.Printf("mercadolibre upload: %s product not found", step)
				result.Error = "product not found for sku"
				results = append(results, result)
				continue
			}
			return nil, fmt.Errorf("error looking up product by sku %q: %w", sku, err)
		}

		existingListings, err := s.channelProductMapRepository.FindAllByProductAndConnection(ctx, product.ID, input.ConnectionID)
		if err != nil {
			return nil, fmt.Errorf("error loading existing listings for product %d: %w", product.ID, err)
		}

		// Nissan (brand id nissanBrandID) never gets more than one listing per
		// connection, even where allows_multiple_listings is true — the sole
		// exception to the per-fitment fan-out. The listing is published with no
		// vehicle fitment attached (mirrors channel_listings' publishReady).
		allowsMultiple := connection.AllowsMultipleListings
		listingVehicleFitmentID := item.VehicleFitmentID
		if product.BrandID != nil && *product.BrandID == nissanBrandID {
			allowsMultiple = false
			listingVehicleFitmentID = nil
		}

		if !allowsMultiple && len(existingListings) > 0 {
			log.Printf("mercadolibre upload: %s product %d already has a listing on connection %d, which does not allow multiple listings", step, product.ID, input.ConnectionID)
			result.Error = "product already has a listing on this connection; this connection does not allow multiple listings per product"
			results = append(results, result)
			continue
		}
		if allowsMultiple && hasExistingFitmentListing(existingListings, listingVehicleFitmentID) {
			log.Printf("mercadolibre upload: %s product %d already has a listing for this vehicle fitment on connection %d", step, product.ID, input.ConnectionID)
			result.Error = "a listing already exists for this vehicle fitment on this connection"
			results = append(results, result)
			continue
		}

		log.Printf("mercadolibre upload: %s resolved product id=%d, creating item", step, product.ID)

		// createItem turns a non-empty missingRequiredAttributes into an error
		// (it would be rejected by MercadoLibre anyway), so only the
		// non-blocking optional ones come back on the success path.
		externalID, _, missingOptionalAttributes, err := s.createItem(ctx, product, input.ConnectionID, name, listingVehicleFitmentID, product.ID, nil, compatDump)
		if err != nil {
			log.Printf("mercadolibre upload: %s failed: %v", step, err)
			result.Error = err.Error()
			results = append(results, result)
			continue
		}
		if len(missingOptionalAttributes) > 0 {
			log.Printf("mercadolibre upload: %s created with missing optional attribute(s): %v", step, missingOptionalAttributes)
		}

		log.Printf("mercadolibre upload: %s done, externalId=%s", step, externalID)
		result.Success = true
		result.ExternalID = externalID
		results = append(results, result)
	}

	log.Printf("mercadolibre upload: batch finished, %d result(s)", len(results))

	return &UploadResult{Results: results}, nil
}

// Publish implements channel_listings.Publisher (duck-typed: no import from
// that package is needed here) by creating title as a brand-new MercadoLibre
// item for product, against vehicleFitmentID, with pictures pulled from
// imageSourceProductID (product.ID itself, unless channel_listings resolved
// product's own cover image to be missing and borrowed one from another
// product in its succession chain — see channel_listings.resolveImageSource).
// Unlike Upload, it performs no existing-listing check of its own — the
// channel_listings orchestrator already decided this (product, connection,
// vehicleFitmentID) has no listing yet before calling Publish.
// officialStoreID is sent through to MercadoLibre's official_store_id item
// field as-is, nil included (so a nil here reaches MercadoLibre as an
// explicit JSON null, not an omitted field — see CreateItemVals). The
// returned missingRequiredAttributes/missingOptionalAttributes list any
// attribute (see resolveCustomAttributes) the product had no value for, split
// by MercadoLibre's own Tags.Required for that attribute. A non-empty
// missingRequiredAttributes fails the publish before the POST /items call
// (errMissingRequiredMercadoLibreAttributes) — MercadoLibre would reject the
// item anyway; missingOptionalAttributes never blocks it.
func (s *MercadoLibreProductSyncService) Publish(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, title string, vehicleFitmentID *int64, imageSourceProductID int64, officialStoreID *int64) (string, []string, []string, error) {
	// compatDump nil: the channel_listings orchestrator calls Publish once per
	// (product, fitment); createNewItem's compat push fetches its own dump.
	return s.createItem(ctx, product, connectionID, title, vehicleFitmentID, imageSourceProductID, officialStoreID, nil)
}

// SyncListingStatus implements channel_listings.StatusSyncer (duck-typed: no
// import from that package is needed here). channel_listings.RefreshListings
// calls this before it walks ecom_channel_product_map, so that by the time
// Refresh (below) runs, every row's status already reflects MercadoLibre's
// live state and Refresh handles a listing the marketplace itself has since put
// under review or paused correctly (a closed one is left alone) —
// otherwise a listing MercadoLibre silently moved to under_review since its
// last local sync would still look "synced" here and get an update call that
// MercadoLibre would reject anyway. It also reconciles category drift the
// same pass (see RefreshChannelProductMapStatusAndCategory), which is why
// Refresh itself no longer needs to detect or send category. Per-row errors
// are carried in RefreshChannelProductMapStatusAndCategory's own result items
// and don't fail this call or stop RefreshListings' batch; only an
// infrastructure-level failure (token, listing load, MercadoLibre status
// fetch) does.
func (s *MercadoLibreProductSyncService) SyncListingStatus(ctx context.Context, connectionID int64) error {
	_, err := s.RefreshChannelProductMapStatusAndCategory(ctx, connectionID)
	return err
}

// Refresh implements channel_listings.Refresher (duck-typed: no import from
// that package is needed here) for an already-published MercadoLibre
// listing. It fires when product's effective price or total stock changed
// since listing.LastSyncedAt (see priceOrStockChangedSince, shared with
// Odoo's Refresh in sync_odoo_products.go) — or unconditionally when the
// listing is paused (see isPaused in the body). A listing under_review is never
// touched here (it is fixed by editing the product and pressing "Resincronizar",
// see Resync). The PUT
// /items call sends only price, stock, and attributes — MercadoLibre's
// update endpoint requires price/stock together regardless of which one
// actually moved, and attributes ride along for free so a custom attribute
// value added to the product after the listing was first published (see
// resolveCustomAttributes) reaches MercadoLibre without a separate call.
// Category is deliberately never sent here: channel_listings.RefreshListings
// calls SyncListingStatus right before this, which already reconciles any
// category drift against MercadoLibre's live state (see
// RefreshChannelProductMapStatusAndCategory) — resending it here would just
// repeat that work with a possibly stale local value. Closed and under_review
// listings are left untouched; paused ones are updated when the product has
// stock and a price (see the isPaused comment in the body).
func (s *MercadoLibreProductSyncService) Refresh(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	externalID := derefString(listing.ExternalID)
	if externalID == "" {
		return false, nil
	}
	if listing.Status == mercadoLibreMapStatusClosed {
		return false, nil
	}
	// under_review is never updated automatically: MercadoLibre won't accept
	// the update until the listing's data is fixed, so the user corrects the
	// product and presses "Resincronizar" (Resync), which does retry it.
	if listing.Status == mercadoLibreMapStatusUnderReview {
		return false, nil
	}
	// A paused listing is updated whenever the product has stock and a price:
	// price/stock are pushed even if nothing changed since the last sync (the
	// listing is often paused only because MercadoLibre still shows no stock),
	// and what happens to its status depends on who paused it. One this service
	// paused itself (paused_reason='zero_stock') on a prior refresh because qty
	// hit 0 and the connection had sync_zero_stock_as_paused on is reactivated
	// here once stock came back. Any other paused listing (user-paused, unknown
	// reason) gets the new price/stock but is never reactivated by us — the sync
	// must not override a human decision — and keeps whatever status
	// MercadoLibre reports afterwards. With no stock or no price there is
	// nothing to push to a paused listing, so it is left alone.
	isPaused := listing.Status == mercadoLibreMapStatusPaused
	isZeroStockPaused := isPaused && derefString(listing.PausedReason) == pausedReasonZeroStock
	// El sku de pinnedSKUPriceOverrideSKU se refresca siempre, sin pasar por el
	// gate de "solo si cambió precio/stock" (ver mercadoLibreRefreshPriceStockGateEnabled
	// más abajo): su precio fijo debe mantenerse en MercadoLibre incluso cuando
	// nada más del producto cambió desde el último sync.
	isPinnedSKU := isPinnedSKUPriceOverride(product.SKU)

	mxnCurrency, err := s.currenciesRepository.FindByCode(ctx, mercadoLibreItemCurrencyID)
	if err != nil {
		return false, fmt.Errorf("error loading %s currency: %w", mercadoLibreItemCurrencyID, err)
	}

	basePrice, priceUpdatedAt, priceListID, err := s.effectivePriceResolver.ResolveInCurrency(ctx, product.ID, mxnCurrency.ID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrProductPriceNotFound) {
			return false, fmt.Errorf("no active price list entry for product %d", product.ID)
		}
		return false, fmt.Errorf("error loading effective price for product %d: %w", product.ID, err)
	}

	stocks, err := s.productStockRepository.FindByProductID(ctx, product.ID)
	if err != nil {
		return false, fmt.Errorf("error loading stock for product %d: %w", product.ID, err)
	}

	if mercadoLibreRefreshPriceStockGateEnabled && !isPaused && !isPinnedSKU && !priceOrStockChangedSince(priceUpdatedAt, stocks, listing.LastSyncedAt) {
		return false, nil
	}

	if basePrice <= 0 {
		return false, nil
	}

	finalPrice, err := s.formulaCalculator.CalculatePrice(ctx, product.BrandID, connectionID, priceListID, basePrice)
	if err != nil {
		return false, fmt.Errorf("error calculating final price for product %d: %w", product.ID, err)
	}
	finalPrice = applyPinnedSKUPriceOverride(product.SKU, finalPrice)

	qtyAvailable, err := s.availableStock(ctx, product.ID, connectionID, stocks)
	if err != nil {
		return false, err
	}

	// Short-circuit when the listing is already paused by our own zero-stock
	// gate and stock is still at 0: there is nothing to send to MercadoLibre
	// (price-only drift on a paused listing isn't worth a PUT), so we just
	// leave the listing as it is. A price change on a different product would
	// still have cleared priceOrStockChangedSince above, which is why this
	// has to be re-checked here after qtyAvailable is computed.
	if isPaused && (qtyAvailable <= 0 || finalPrice <= 0) {
		return false, nil
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return false, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}

	shouldPause, err := s.shouldPauseForZeroStock(ctx, connection, product.ID, qtyAvailable)
	if err != nil {
		return false, err
	}

	accessToken, err := s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return false, fmt.Errorf("error getting mercadolibre access token for connection %d: %w", connectionID, err)
	}

	externalCategoryID := derefString(listing.ExternalCategoryID)

	// mercadoLibreRefreshAttributesEnabled temporarily disabled: attributes
	// only need to be sent once, on Publish (item creation) — Refresh no
	// longer resends them on every price/stock push.
	var attributes []mercadoLibreInfra.ItemAttribute
	if mercadoLibreRefreshAttributesEnabled {
		attributes = s.resolvePackageAttributes(ctx, product.ID)
		if externalCategoryID != "" {
			customAttributes, _, _, err := s.resolveCustomAttributes(ctx, product, connectionID, externalCategoryID)
			if err != nil {
				return false, fmt.Errorf("error resolving custom attributes for product %d: %w", product.ID, err)
			}
			attributes = append(attributes, customAttributes...)
		}
	}

	// mercadoLibreRefreshFamilyNameEnabled temporarily enabled: see its doc
	// comment. Reconstructs the same family_name Publish would send today
	// ("<listing.ListingTitle> Original <brand name>" for Nissan, "<title>
	// <brand name>" otherwise) from what's already on
	// ecom_channel_product_map/ecom_brands — no need to touch listingName
	// input, since Refresh never receives it. Left empty (omitted from the
	// request) when the flag is off or the brand can't be resolved, so a
	// missing brand never blanks out an existing title.
	var familyName string
	if mercadoLibreRefreshFamilyNameEnabled && product.BrandID != nil {
		brand, err := s.brandsRepository.FindByID(ctx, *product.BrandID)
		if err != nil {
			log.Printf("mercadolibre: product %d — error loading brand %d for family_name refresh, leaving title unchanged: %v", product.ID, *product.BrandID, err)
		} else {
			familyName = mercadoLibreFamilyName(product.BrandID, derefString(listing.ListingTitle), brand.Name, product.PartNumber)
		}
	}

	if err := s.itemsHandler.UpdateItem(ctx, mercadoLibreInfra.UpdateItemRequest{
		AccessToken: accessToken,
		ExternalID:  externalID,
		Vals: mercadoLibreInfra.UpdateItemVals{
			Price:             finalPrice,
			AvailableQuantity: qtyAvailable,
			FamilyName:        familyName,
			Attributes:        attributes,
		},
	}); err != nil {
		return false, fmt.Errorf("error updating mercadolibre item %s for product %d: %w", externalID, product.ID, err)
	}

	// Status transition: either we're about to pause an active listing because
	// stock dropped to 0 (and the connection opted into that), or we're
	// reactivating a listing we paused ourselves on a prior refresh now that
	// stock came back. Every other case keeps the status it already has.
	nextMapStatus := mercadoLibreMapStatusSynced
	nextPausedReason := ""
	switch {
	case shouldPause && !isZeroStockPaused:
		if err := s.itemsHandler.UpdateItemStatus(ctx, mercadoLibreInfra.UpdateItemStatusRequest{
			AccessToken: accessToken,
			ExternalID:  externalID,
			Status:      mercadoLibreStatusPaused,
		}); err != nil {
			return false, fmt.Errorf("error pausing mercadolibre item %s for product %d: %w", externalID, product.ID, err)
		}
		nextMapStatus = mercadoLibreMapStatusPaused
		nextPausedReason = pausedReasonZeroStock
		log.Printf("mercadolibre: listing %s paused (zero_stock) for product %d", externalID, product.ID)
	case isZeroStockPaused && qtyAvailable > 0:
		if err := s.itemsHandler.UpdateItemStatus(ctx, mercadoLibreInfra.UpdateItemStatusRequest{
			AccessToken: accessToken,
			ExternalID:  externalID,
			Status:      "active",
		}); err != nil {
			return false, fmt.Errorf("error reactivating mercadolibre item %s for product %d: %w", externalID, product.ID, err)
		}
		log.Printf("mercadolibre: listing %s reactivated (stock back) for product %d", externalID, product.ID)
	case isPaused && !isZeroStockPaused:
		// Paused by someone else: price/stock were pushed, but the status is
		// whatever MercadoLibre says now (it reactivates an out-of-stock
		// listing on its own); a listing that stays paused is recorded as
		// user-paused so no later refresh reactivates it.
		live, subStatus, _ := s.liveListingState(ctx, accessToken, externalID, listing.Status)
		nextMapStatus = live
		nextPausedReason = pausedReasonFor(live, derefString(listing.PausedReason), subStatus)
	case !isPaused && qtyAvailable <= 0:
		// Stock 0 sin pausa propia: MercadoLibre puede haberla pausado solo.
		nextMapStatus, nextPausedReason = s.stateAfterZeroStockPush(ctx, accessToken, externalID)
	}

	if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
		ProductID:          product.ID,
		ConnectionID:       connectionID,
		VehicleFitmentID:   listing.VehicleFitmentID,
		ListingTitle:       derefString(listing.ListingTitle),
		ExternalID:         externalID,
		ExternalCategoryID: externalCategoryID,
		Status:             nextMapStatus,
		PausedReason:       nextPausedReason,
		ActorID:            systemMercadoLibreSyncActorID,
	}); err != nil {
		return false, fmt.Errorf("error recording channel product map for product %d: %w", product.ID, err)
	}

	return true, nil
}

// Resync implements channel_listings.FullRefresher (duck-typed: no import
// from that package is needed here) for an already-published MercadoLibre
// listing. Unlike Refresh, it always calls out (no price/stock-changed gate)
// and always resends attributes (package dimensions plus category-specific
// custom attributes — the same building blocks Refresh uses behind
// mercadoLibreRefreshAttributesEnabled, here unconditional) plus description
// and pictures. It deliberately never sends FamilyName (title) or
// CategoryID: MercadoLibre rejects changing either once a listing already
// exists (title outright on items with sales — see
// mercadoLibreRefreshFamilyNameEnabled's doc comment; category is treated
// the same way here, left to RefreshChannelProductMapStatusAndCategory to
// keep in sync from MercadoLibre's own side instead). It also reports the
// product's vehicle compatibilities (non-fatal, see the end of this method).
func (s *MercadoLibreProductSyncService) Resync(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	return s.resync(ctx, product, connectionID, listing, false)
}

// ResyncPriceStock implements channel_listings.PriceStockResyncer, used by the
// connection-wide bulk resync: same rules and status transitions as Resync, but
// it never resolves or sends attributes, description, pictures or vehicle
// compatibilities (those are only resent by the per-product Resync).
func (s *MercadoLibreProductSyncService) ResyncPriceStock(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	return s.resync(ctx, product, connectionID, listing, true)
}

func (s *MercadoLibreProductSyncService) resync(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO, priceStockOnly bool) (bool, error) {
	externalID := derefString(listing.ExternalID)
	if externalID == "" {
		return false, nil
	}
	if listing.Status == mercadoLibreMapStatusClosed {
		return false, nil
	}
	// Resync treats paused the same way Refresh does (see its isPaused comment):
	// updated whenever the product has stock and a price. Pictures/attributes
	// are deliberately resent as part of the usual Resync flow, since
	// reactivating a listing is a good moment to also refresh them in case
	// anything changed while it was paused. under_review is the one status that
	// is only ever touched from here: it can't be updated automatically, so the
	// user fixes the product's data and presses "Resincronizar", which retries it.
	isPaused := listing.Status == mercadoLibreMapStatusPaused
	isZeroStockPaused := isPaused && derefString(listing.PausedReason) == pausedReasonZeroStock
	isUnderReview := listing.Status == mercadoLibreMapStatusUnderReview

	mxnCurrency, err := s.currenciesRepository.FindByCode(ctx, mercadoLibreItemCurrencyID)
	if err != nil {
		return false, fmt.Errorf("error loading %s currency: %w", mercadoLibreItemCurrencyID, err)
	}

	basePrice, _, priceListID, err := s.effectivePriceResolver.ResolveInCurrency(ctx, product.ID, mxnCurrency.ID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrProductPriceNotFound) {
			return false, fmt.Errorf("no active price list entry for product %d", product.ID)
		}
		return false, fmt.Errorf("error loading effective price for product %d: %w", product.ID, err)
	}

	stocks, err := s.productStockRepository.FindByProductID(ctx, product.ID)
	if err != nil {
		return false, fmt.Errorf("error loading stock for product %d: %w", product.ID, err)
	}

	// Sin precio base (antes de la fórmula) no se sincroniza, aunque la fórmula
	// deje un precio final > 0 (p. ej. por montos fijos).
	if basePrice <= 0 {
		return false, nil
	}

	finalPrice, err := s.formulaCalculator.CalculatePrice(ctx, product.BrandID, connectionID, priceListID, basePrice)
	if err != nil {
		return false, fmt.Errorf("error calculating final price for product %d: %w", product.ID, err)
	}
	finalPrice = applyPinnedSKUPriceOverride(product.SKU, finalPrice)

	qtyAvailable, err := s.availableStock(ctx, product.ID, connectionID, stocks)
	if err != nil {
		return false, err
	}

	// The manual resync is mandatory: it is never skipped because of the
	// listing's status or the product's stock (zero stock, paused, ...). The only
	// reason not to push is a zero price.
	if finalPrice <= 0 {
		return false, nil
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return false, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}

	shouldPause, err := s.shouldPauseForZeroStock(ctx, connection, product.ID, qtyAvailable)
	if err != nil {
		return false, err
	}

	accessToken, err := s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return false, fmt.Errorf("error getting mercadolibre access token for connection %d: %w", connectionID, err)
	}

	externalCategoryID := derefString(listing.ExternalCategoryID)

	// Empty attributes are omitted from the payload (omitempty), so a
	// price/stock-only push leaves the listing's attributes untouched.
	var attributes []mercadoLibreInfra.ItemAttribute
	if !priceStockOnly {
		attributes = s.resolvePackageAttributes(ctx, product.ID)
		if externalCategoryID != "" {
			customAttributes, _, _, err := s.resolveCustomAttributes(ctx, product, connectionID, externalCategoryID)
			if err != nil {
				return false, fmt.Errorf("error resolving custom attributes for product %d: %w", product.ID, err)
			}
			attributes = append(attributes, customAttributes...)
		}
	}

	if err := s.itemsHandler.UpdateItem(ctx, mercadoLibreInfra.UpdateItemRequest{
		AccessToken: accessToken,
		ExternalID:  externalID,
		Vals: mercadoLibreInfra.UpdateItemVals{
			Price:             finalPrice,
			AvailableQuantity: qtyAvailable,
			Attributes:        attributes,
		},
	}); err != nil {
		// The update may have been rejected precisely because MercadoLibre moved
		// the listing to under_review/closed (or paused it) since the last sync:
		// record whatever status it reports now, so the local state never stays
		// "synced" for a listing that isn't.
		s.reconcileStatusAfterFailedUpdate(ctx, accessToken, product.ID, connectionID, listing, externalCategoryID)
		if isUnderReview {
			log.Printf("mercadolibre: resync — listing %s still under review, leaving status unchanged: %v", externalID, err)
			return false, nil
		}
		return false, fmt.Errorf("error updating mercadolibre item %s for product %d: %w", externalID, product.ID, err)
	}

	if !priceStockOnly {
		if err := s.resyncContent(ctx, accessToken, externalID, product); err != nil {
			return false, err
		}
	}

	// Same status-transition dance as Refresh: pause if the connection asked
	// us to and stock just dropped to 0, or reactivate if we had paused it
	// ourselves and stock came back. Pictures/attributes have already been
	// resent above regardless.
	nextMapStatus := mercadoLibreMapStatusSynced
	nextPausedReason := ""
	switch {
	case shouldPause && !isZeroStockPaused:
		if err := s.itemsHandler.UpdateItemStatus(ctx, mercadoLibreInfra.UpdateItemStatusRequest{
			AccessToken: accessToken,
			ExternalID:  externalID,
			Status:      mercadoLibreStatusPaused,
		}); err != nil {
			return false, fmt.Errorf("error pausing mercadolibre item %s for product %d: %w", externalID, product.ID, err)
		}
		nextMapStatus = mercadoLibreMapStatusPaused
		nextPausedReason = pausedReasonZeroStock
		log.Printf("mercadolibre: resync — listing %s paused (zero_stock) for product %d", externalID, product.ID)
	case isZeroStockPaused && qtyAvailable > 0:
		if err := s.itemsHandler.UpdateItemStatus(ctx, mercadoLibreInfra.UpdateItemStatusRequest{
			AccessToken: accessToken,
			ExternalID:  externalID,
			Status:      "active",
		}); err != nil {
			return false, fmt.Errorf("error reactivating mercadolibre item %s for product %d: %w", externalID, product.ID, err)
		}
		log.Printf("mercadolibre: resync — listing %s reactivated (stock back) for product %d", externalID, product.ID)
	case isZeroStockPaused:
		// Still out of stock: everything was resent above, but the listing stays
		// paused for zero stock (the upsert below must not mark it synced).
		nextMapStatus = mercadoLibreMapStatusPaused
		nextPausedReason = pausedReasonZeroStock
	case isPaused && !isZeroStockPaused:
		// Paused by someone else: see Refresh — record whatever status
		// MercadoLibre reports now, never reactivating it ourselves.
		live, subStatus, _ := s.liveListingState(ctx, accessToken, externalID, listing.Status)
		nextMapStatus = live
		nextPausedReason = pausedReasonFor(live, derefString(listing.PausedReason), subStatus)
	case isUnderReview:
		// Que acepte el envío no significa que haya salido de revisión: se guarda
		// lo que diga ahora, sin perder una pausa propia por falta de stock.
		live, subStatus, _ := s.liveListingState(ctx, accessToken, externalID, listing.Status)
		nextMapStatus = live
		nextPausedReason = pausedReasonFor(live, derefString(listing.PausedReason), subStatus)
	case !isPaused && qtyAvailable <= 0:
		// Stock 0 sin pausa propia: MercadoLibre puede haberla pausado solo.
		nextMapStatus, nextPausedReason = s.stateAfterZeroStockPush(ctx, accessToken, externalID)
	}

	if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
		ProductID:          product.ID,
		ConnectionID:       connectionID,
		VehicleFitmentID:   listing.VehicleFitmentID,
		ListingTitle:       derefString(listing.ListingTitle),
		ExternalID:         externalID,
		ExternalCategoryID: externalCategoryID,
		Status:             nextMapStatus,
		PausedReason:       nextPausedReason,
		ActorID:            systemMercadoLibreSyncActorID,
	}); err != nil {
		return false, fmt.Errorf("error recording channel product map for product %d: %w", product.ID, err)
	}

	// Report the product's vehicle compatibilities too, same as at creation.
	// Non-fatal: price/stock/attributes/pictures are already updated, and a
	// compatibilities failure shouldn't mark the whole resync as failed.
	if !priceStockOnly && s.compatibilityService != nil {
		outcome, err := s.compatibilityService.PushForNewListing(ctx, accessToken, externalID, product, nil)
		switch {
		case err != nil:
			log.Printf("mercadolibre: resync — product %d: compatibilities push failed for externalId=%s: %v", product.ID, externalID, err)
		case outcome.Error != "":
			log.Printf("mercadolibre: resync — product %d: compatibilities push errored for externalId=%s: %s", product.ID, externalID, outcome.Error)
		case outcome.Skipped:
			log.Printf("mercadolibre: resync — product %d: compatibilities push skipped for externalId=%s: %s", product.ID, externalID, outcome.SkipReason)
		default:
			log.Printf("mercadolibre: resync — product %d: %d vehicle compatibilit(ies) reported for externalId=%s", product.ID, outcome.CreatedCompatibilitiesCount, externalID)
		}
	}

	return true, nil
}

// resyncContent resends the listing's description and pictures from the
// product's current data; each one is skipped when the product has none.
func (s *MercadoLibreProductSyncService) resyncContent(ctx context.Context, accessToken, externalID string, product *mysqlInfra.ProductDTO) error {
	if product.Description != nil && strings.TrimSpace(*product.Description) != "" {
		if err := s.itemsHandler.UpdateItemDescription(ctx, mercadoLibreInfra.UpdateItemDescriptionRequest{
			AccessToken: accessToken,
			ExternalID:  externalID,
			PlainText:   *product.Description,
		}); err != nil {
			return fmt.Errorf("error updating mercadolibre item description %s for product %d: %w", externalID, product.ID, err)
		}
	}

	images, err := s.productImagesRepository.FindAllByProductID(ctx, product.ID)
	if err != nil {
		return fmt.Errorf("error loading images for product %d: %w", product.ID, err)
	}
	if len(images) == 0 {
		return nil
	}
	pictures := make([]mercadoLibreInfra.ItemPicture, 0, len(images))
	for _, image := range images {
		file, err := s.filesRepository.FindByID(ctx, image.FileID)
		if err != nil {
			return fmt.Errorf("error loading file %d for product %d: %w", image.FileID, product.ID, err)
		}
		pictures = append(pictures, mercadoLibreInfra.ItemPicture{Source: file.Path})
	}
	if err := s.itemsHandler.UpdateItemPictures(ctx, mercadoLibreInfra.UpdateItemPicturesRequest{
		AccessToken: accessToken,
		ExternalID:  externalID,
		Pictures:    pictures,
	}); err != nil {
		return fmt.Errorf("error updating mercadolibre item pictures %s for product %d: %w", externalID, product.ID, err)
	}
	return nil
}

// SyncCompatibilities implements channel_listings.CompatibilitiesSyncer: it
// reports only the product's vehicle compatibilities to an already-published
// listing, independent of price/stock and of the listing being paused (a
// listing MercadoLibre paused for incomplete_compatibilities is exactly the
// case this exists for). Unlike the best-effort push inside Resync, errors
// are returned so the user sees them.
func (s *MercadoLibreProductSyncService) SyncCompatibilities(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, string, error) {
	if s.compatibilityService == nil {
		return false, "", fmt.Errorf("mercadolibre compatibilities service is not configured")
	}
	externalID := strings.TrimSpace(derefString(listing.ExternalID))
	if externalID == "" {
		return false, "la publicación todavía no tiene id externo", nil
	}
	if listing.Status == mercadoLibreMapStatusClosed {
		return false, "la publicación está cerrada", nil
	}

	accessToken, err := s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return false, "", fmt.Errorf("error getting mercadolibre access token for connection %d: %w", connectionID, err)
	}

	outcome, err := s.compatibilityService.PushForNewListing(ctx, accessToken, externalID, product, nil)
	if err != nil {
		return false, "", err
	}
	if outcome.Error != "" {
		return false, "", errors.New(outcome.Error)
	}
	if outcome.Skipped {
		return false, outcome.SkipReason, nil
	}
	return outcome.CreatedCompatibilitiesCount > 0,
		fmt.Sprintf("%d compatibilidad(es) reportada(s)", outcome.CreatedCompatibilitiesCount), nil
}

// CloseListing sets listing's item to "closed" on MercadoLibre and records the
// row as closed locally, so the next publish creates a fresh listing for it
// (channel_listings.publishOne ignores closed rows). The caller decides which
// rows are eligible; only the marketplace call or the local write can fail.
func (s *MercadoLibreProductSyncService) CloseListing(ctx context.Context, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) error {
	externalID := strings.TrimSpace(derefString(listing.ExternalID))
	if externalID == "" {
		return fmt.Errorf("listing %d has no external id", listing.ID)
	}

	accessToken, err := s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return fmt.Errorf("error getting mercadolibre access token: %w", err)
	}

	if err := s.itemsHandler.UpdateItemStatus(ctx, mercadoLibreInfra.UpdateItemStatusRequest{
		AccessToken: accessToken,
		ExternalID:  externalID,
		Status:      "closed",
	}); err != nil {
		return fmt.Errorf("error closing mercadolibre item %s: %w", externalID, err)
	}

	if err := s.channelProductMapRepository.UpdateStatus(ctx, listing.ID, mercadoLibreMapStatusClosed, ""); err != nil {
		return fmt.Errorf("mercadolibre item %s closed but local status not saved: %w", externalID, err)
	}

	return nil
}

// shouldPauseForZeroStock answers the one question Refresh/Resync/Upload each
// ask before deciding whether a listing is eligible for the sync_zero_stock_
// as_paused flow: the connection must opt in, the product must have 0 total
// available quantity, and (because a paused listing still carries a cover
// image to the shopper) it must have an image flagged is_first. Returning
// false means "treat it as regular stock=qty on an active listing"; true
// means "publish or keep this listing paused with reason=zero_stock". It
// deliberately doesn't check price: a product without a price never reaches
// these paths, since the resolvers already fail earlier.
func (s *MercadoLibreProductSyncService) shouldPauseForZeroStock(ctx context.Context, conn *mysqlInfra.ChannelConnectionDTO, productID int64, qtyAvailable int) (bool, error) {
	if conn == nil || !conn.SyncZeroStockAsPaused || qtyAvailable > 0 {
		return false, nil
	}
	hasCover, err := s.productHasCoverImage(ctx, productID)
	if err != nil {
		return false, err
	}
	return hasCover, nil
}

// productHasCoverImage reports whether product has at least one non-deleted
// image flagged is_first — the gate for the sync_zero_stock_as_paused flow,
// since publishing a listing with no cover picture would just make the
// paused item look broken to shoppers.
func (s *MercadoLibreProductSyncService) productHasCoverImage(ctx context.Context, productID int64) (bool, error) {
	images, err := s.productImagesRepository.FindAllByProductID(ctx, productID)
	if err != nil {
		return false, fmt.Errorf("error loading images for product %d: %w", productID, err)
	}
	for _, img := range images {
		if img.IsFirst {
			return true, nil
		}
	}
	return false, nil
}

// hasExistingFitmentListing reports whether existing already contains a row
// for fitmentID — nil matching nil (the general listing) or an equal
// non-nil id (the same vehicle compatibility).
func hasExistingFitmentListing(existing []mysqlInfra.ChannelProductMapDTO, fitmentID *int64) bool {
	for _, e := range existing {
		if fitmentIDsEqual(e.VehicleFitmentID, fitmentID) {
			return true
		}
	}
	return false
}

func fitmentIDsEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// reconcileStatusAfterFailedUpdate re-reads listing's live status on
// MercadoLibre after an UpdateItem rejection and, when it differs from the
// recorded one, persists it in ecom_channel_product_map (a listing MercadoLibre
// moved to under_review/closed, or that someone paused, would otherwise stay
// "synced" locally). Best effort: if the live status can't be read or saved
// the original update error is still what the caller reports.
func (s *MercadoLibreProductSyncService) reconcileStatusAfterFailedUpdate(ctx context.Context, accessToken string, productID, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO, externalCategoryID string) {
	externalID := derefString(listing.ExternalID)
	liveStatus, subStatus, _ := s.liveListingState(ctx, accessToken, externalID, listing.Status)
	if liveStatus == listing.Status {
		return
	}

	if err := s.channelProductMapRepository.ApplyMarketplaceState(ctx, listing.ID, mysqlInfra.MarketplaceStateInput{
		Status:             liveStatus,
		PausedReason:       pausedReasonFor(liveStatus, derefString(listing.PausedReason), subStatus),
		ExternalCategoryID: externalCategoryID,
		ActorID:            systemMercadoLibreSyncActorID,
	}); err != nil {
		log.Printf("mercadolibre: listing %s — could not record live status %q after a failed update: %v", externalID, liveStatus, err)
		return
	}
	log.Printf("mercadolibre: listing %s status reconciled %q -> %q after a failed update", externalID, listing.Status, liveStatus)
}

// foldMercadoLibreStatus maps a raw MercadoLibre item status (plus its
// sub_status entries) onto ecom_channel_product_map's status column.
// sub_status is checked first and wins over status: a listing reported as
// "under_review" with sub_status "forbidden" folds to
// mercadoLibreMapStatusClosed, not "under_review" — MercadoLibre's own docs
// confirm this specific combination never recovers through the normal
// review flow, so treating it as merely "under review" would make
// RefreshChannelProductMapStatus (and anything gating on the closed /
// under_review statuses) keep expecting it to come back on its own. Absent
// that, under_review and paused each map to their own distinct value; closed
// and inactive (both unmodifiable on MercadoLibre) fold into
// mercadoLibreMapStatusClosed; every other status (active, ...) folds into
// mercadoLibreMapStatusSynced.
func foldMercadoLibreStatus(rawStatus string, subStatus []string) string {
	for _, s := range subStatus {
		if strings.EqualFold(strings.TrimSpace(s), mercadoLibreSubStatusForbidden) {
			return mercadoLibreMapStatusClosed
		}
	}

	switch strings.ToLower(strings.TrimSpace(rawStatus)) {
	case mercadoLibreStatusUnderReview:
		return mercadoLibreMapStatusUnderReview
	case mercadoLibreStatusPaused:
		return mercadoLibreMapStatusPaused
	case mercadoLibreStatusClosed, mercadoLibreStatusInactive:
		// MercadoLibre rejects every modification of a closed or inactive item
		// ("price is not modifiable", ...), so it is as dead as a forbidden one.
		return mercadoLibreMapStatusClosed
	default:
		return mercadoLibreMapStatusSynced
	}
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// createItem resolves product's current price/stock/access token and
// creates a brand new MercadoLibre listing under listingName (rather than
// product.Name, so the same product can be listed more than once with
// different names), recording it against vehicleFitmentID. Pictures come
// from imageSourceProductID, not necessarily product.ID (see Publish).
func (s *MercadoLibreProductSyncService) createItem(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listingName string, vehicleFitmentID *int64, imageSourceProductID int64, officialStoreID *int64, compatDump []mercadoLibreInfra.DomainDumpEntry) (string, []string, []string, error) {
	finalPrice, qtyAvailable, accessToken, err := s.resolvePriceStockAndToken(ctx, product.ID, product.SKU, product.BrandID, connectionID)
	if err != nil {
		return "", nil, nil, err
	}

	return s.createNewItem(ctx, product, connectionID, listingName, vehicleFitmentID, accessToken, finalPrice, qtyAvailable, imageSourceProductID, officialStoreID, compatDump)
}

// TEMPORARY: sku pinnedSKUPriceOverrideSKU is pinned to a fixed MXN price on
// MercadoLibre only (Odoo is untouched), overriding whatever its pricing
// formula would otherwise compute. Every listing for this sku ends up at
// this price: resolvePriceStockAndToken's single computed finalPrice is
// applied to every one of a product's existing listings by
// updateExistingListings, and a connection with allow_multi=true publishes
// one listing per vehicle fitment via a separate createItem call each —
// each going through this same override independently. Remove
// pinnedSKUPriceOverrideSKU/pinnedSKUPriceOverridePrice,
// applyPinnedSKUPriceOverride, and its two call sites (here and in Refresh)
// once no longer needed.
const (
	pinnedSKUPriceOverrideSKU   = "22042021OM"
	pinnedSKUPriceOverridePrice = 110.00
)

// applyPinnedSKUPriceOverride returns pinnedSKUPriceOverridePrice when sku
// matches pinnedSKUPriceOverrideSKU (case-insensitive), otherwise price
// unchanged.
func applyPinnedSKUPriceOverride(sku string, price float64) float64 {
	if isPinnedSKUPriceOverride(sku) {
		return pinnedSKUPriceOverridePrice
	}
	return price
}

// isPinnedSKUPriceOverride reports whether sku is pinnedSKUPriceOverrideSKU
// (case-insensitive) — shared by applyPinnedSKUPriceOverride and Refresh's
// price/stock-changed gate bypass, so the pinned sku's fixed MercadoLibre
// price keeps being pushed on every refresh even when nothing else about the
// product changed.
func isPinnedSKUPriceOverride(sku string) bool {
	return strings.EqualFold(strings.TrimSpace(sku), pinnedSKUPriceOverrideSKU)
}

// nissanBrandID is ecom_brands.id for "Nissan" in this deployment's seed
// data — hardcoded rather than resolved by name/code since no
// BrandsRepository.FindByCode/FindByName exists today (mirrors
// pinnedSKUPriceOverrideSKU's hardcoded-identifier approach above).
const nissanBrandID int64 = 1

// omnipartsBrandID is ecom_brands.id for "Omniparts" in this deployment's
// seed data — hardcoded rather than resolved by name/code, same as
// nissanBrandID above. Brand-new MercadoLibre listings for this brand must be
// assigned to Omniparts' Official Store: a publish request sends
// official_store_id = null by default (no store), and createNewItem forces it
// to omnipartsOfficialStoreID for this brand, overriding whatever the request
// carried.
const omnipartsBrandID int64 = 36

// omnipartsOfficialStoreID is the MercadoLibre official_store_id for the
// Omniparts Official Store in this deployment.
const omnipartsOfficialStoreID int64 = 71022

// Nissan has no Official Store of its own in this deployment (the one that
// backed its listings was removed on MercadoLibre's side), so its new listings
// go out with official_store_id = null unless the publish request names a store.
// Accounts of type "brand" reject a listing without one, which is why an
// explicit choice must reach MercadoLibre. See resolveOfficialStoreID.

// resolveOfficialStoreID returns the Official Store a new listing goes to.
// Omniparts is pinned to its store, overriding the request; every other brand,
// Nissan included, keeps what the request asked for (nil = no store).
func resolveOfficialStoreID(brandID *int64, requested *int64) *int64 {
	if brandID != nil && *brandID == omnipartsBrandID {
		storeID := omnipartsOfficialStoreID
		return &storeID
	}
	return requested
}

// nissanOriginalSuffix is appended to the title portion of Nissan-branded
// listings' MercadoLibre family_name — producing "<title> Original <brand>"
// — to flag them as genuine Nissan parts, distinct from third-party
// compatible parts sold under other brands. It only affects what's sent to
// MercadoLibre — never ecom_products.name or the category prediction query,
// which stays title+brand-name-only.
const nissanOriginalSuffix = "Original"

// withNissanOriginalSuffix appends nissanOriginalSuffix to name when
// brandID is nissanBrandID, otherwise returns name unchanged. Callers apply
// this to the title alone, then append the brand name afterward, so the
// suffix always lands between the two ("<title> Original <brand>").
func withNissanOriginalSuffix(brandID *int64, name string) string {
	if brandID != nil && *brandID == nissanBrandID {
		return strings.TrimSpace(name + " " + nissanOriginalSuffix)
	}
	return name
}

// mercadoLibreFamilyNameMaxRunes is MercadoLibre's cap for family_name (title).
const mercadoLibreFamilyNameMaxRunes = 60

// mercadoLibreFamilyName builds the family_name (title) sent to MercadoLibre:
// "<title> [Original] <brand>" (see withNissanOriginalSuffix) followed by the
// product's part number, e.g. "Filtro De Cabina Nissan SAR1234". The part
// number is only appended when the title does not already contain it (as a
// whole token, case-insensitive), and never when the result would exceed
// MercadoLibre's 60-character cap — then the title is sent as it was before
// rather than truncating its words.
func mercadoLibreFamilyName(brandID *int64, listingName, brandName, partNumber string) string {
	title := strings.TrimSpace(withNissanOriginalSuffix(brandID, listingName) + " " + brandName)

	partNumber = strings.TrimSpace(partNumber)
	if partNumber == "" || indexOfToken(title, strings.ToUpper(partNumber)) >= 0 {
		return title
	}

	withPartNumber := title + " " + partNumber
	if utf8.RuneCountInString(withPartNumber) > mercadoLibreFamilyNameMaxRunes {
		return title
	}
	return withPartNumber
}

// mercadoLibreRefreshPriceStockGateEnabled gates Refresh so it only calls out
// to MercadoLibre when product's price or stock actually changed since
// listing.LastSyncedAt (priceOrStockChangedSince below) — see
// odooRefreshPriceStockGateEnabled in sync_odoo_products.go for the same gate
// on Odoo's Refresh, toggled independently. Note: this alone does NOT resend
// package attributes (SELLER_PACKAGE_*) — Refresh only includes those when
// mercadoLibreRefreshAttributesEnabled is also true.
const mercadoLibreRefreshPriceStockGateEnabled = true

// mercadoLibreRefreshAttributesEnabled controls whether Refresh sends item
// attributes (package dimensions plus category-specific custom attributes)
// on every price/stock push. Kept disabled: attributes only need to reach
// MercadoLibre once, at Publish (item creation) — a plain refresh must only
// ever send price and stock, never attributes.
const mercadoLibreRefreshAttributesEnabled = false

// mercadoLibreRefreshFamilyNameEnabled controls whether Refresh resends
// family_name (title) on every price/stock push. Kept disabled: title only
// needs to reach MercadoLibre once, at Publish — same reason as
// mercadoLibreRefreshAttributesEnabled. MercadoLibre also rejects
// family_name changes outright on items that already have sales
// (sold_quantity > 0), so a plain refresh must never send it.
const mercadoLibreRefreshFamilyNameEnabled = false

// resolvePriceStockAndToken computes the current MXN price (via
// formulaCalculator, resolved against brandID, then
// applyPinnedSKUPriceOverride) and total stock for a product, and ensures a
// valid MercadoLibre access token for connectionID — the inputs both
// createItem and UpdatePricesAndStock need before talking to MercadoLibre.
func (s *MercadoLibreProductSyncService) resolvePriceStockAndToken(ctx context.Context, productID int64, sku string, brandID *int64, connectionID int64) (finalPrice float64, qtyAvailable int, accessToken string, err error) {
	log.Printf("mercadolibre: product %d — resolving %s currency", productID, mercadoLibreItemCurrencyID)
	mxnCurrency, err := s.currenciesRepository.FindByCode(ctx, mercadoLibreItemCurrencyID)
	if err != nil {
		return 0, 0, "", fmt.Errorf("error loading %s currency: %w", mercadoLibreItemCurrencyID, err)
	}

	log.Printf("mercadolibre: product %d — resolving effective price", productID)
	basePrice, _, priceListID, err := s.effectivePriceResolver.ResolveInCurrency(ctx, productID, mxnCurrency.ID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrProductPriceNotFound) {
			return 0, 0, "", fmt.Errorf("no active price list entry for product %d: %w", productID, err)
		}
		return 0, 0, "", fmt.Errorf("error loading effective price for product %d: %w", productID, err)
	}
	// El precio base (antes de la fórmula) debe existir: la fórmula puede sumar
	// montos fijos y dejar un precio final > 0 a partir de un precio base de 0.
	if basePrice <= 0 {
		return 0, 0, "", fmt.Errorf("el producto %d no tiene precio base (> 0) asignado; no se puede publicar: %w", productID, mysqlInfra.ErrProductPriceNotFound)
	}
	finalPrice, err = s.formulaCalculator.CalculatePrice(ctx, brandID, connectionID, priceListID, basePrice)
	if err != nil {
		return 0, 0, "", fmt.Errorf("error calculating final price for product %d: %w", productID, err)
	}
	finalPrice = applyPinnedSKUPriceOverride(sku, finalPrice)
	log.Printf("mercadolibre: product %d — base price=%.2f, final price=%.2f", productID, basePrice, finalPrice)

	log.Printf("mercadolibre: product %d — summing stock", productID)
	qtyAvailable, err = s.sumAvailableStock(ctx, productID, connectionID)
	if err != nil {
		return 0, 0, "", fmt.Errorf("error summing stock for product %d: %w", productID, err)
	}
	log.Printf("mercadolibre: product %d — qty available=%d", productID, qtyAvailable)

	log.Printf("mercadolibre: product %d — ensuring valid access token for connection %d", productID, connectionID)
	accessToken, err = s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return 0, 0, "", fmt.Errorf("error getting mercadolibre access token for connection %d: %w", connectionID, err)
	}
	log.Printf("mercadolibre: product %d — access token ready", productID)

	return finalPrice, qtyAvailable, accessToken, nil
}

// updateListingsOutcome reports what UpdatePricesAndStock did for a
// product's existing listings: which ones got price/stock refreshed, and
// which were left alone because of their status.
type updateListingsOutcome struct {
	UpdatedExternalIDs []string
	SkippedExternalIDs []string
}

// updateExistingListings refreshes price/stock on every one of a product's
// existing listings — no pictures/attributes/category/title, since those
// only apply when creating a new listing. Listings whose last known status
// is closed or under_review are left untouched, and a paused one is updated
// only while the product has stock and a price (see the loop body).
// A single listing's update failing does
// not stop the others from being attempted; the first such error is still
// returned (after every listing has been tried) so the batch caller can
// report it.
func (s *MercadoLibreProductSyncService) updateExistingListings(
	ctx context.Context,
	product *mysqlInfra.ProductDTO,
	existingListings []mysqlInfra.ChannelProductMapDTO,
	accessToken string,
	finalPrice float64,
	qtyAvailable int,
) (*updateListingsOutcome, error) {
	outcome := &updateListingsOutcome{}
	var firstErr error

	for _, listing := range existingListings {
		externalID := derefString(listing.ExternalID)
		if externalID == "" {
			continue
		}

		// closed (unrecoverable) and under_review (fixed by editing the product
		// and pressing "Resincronizar") are never updated from here; a paused
		// listing is, but only while the product has stock and a price.
		isPaused := listing.Status == mercadoLibreMapStatusPaused
		if listing.Status == mercadoLibreMapStatusClosed || listing.Status == mercadoLibreMapStatusUnderReview ||
			(isPaused && (qtyAvailable <= 0 || finalPrice <= 0)) {
			log.Printf("mercadolibre update: product %d — listing %s is %s, skipping", product.ID, externalID, listing.Status)
			outcome.SkippedExternalIDs = append(outcome.SkippedExternalIDs, externalID)
			continue
		}

		log.Printf("mercadolibre update: product %d — calling PUT /items/%s (price/stock/package dimensions)", product.ID, externalID)
		if err := s.itemsHandler.UpdateItem(ctx, mercadoLibreInfra.UpdateItemRequest{
			AccessToken: accessToken,
			ExternalID:  externalID,
			Vals: mercadoLibreInfra.UpdateItemVals{
				Price:             finalPrice,
				AvailableQuantity: qtyAvailable,
				Attributes:        s.resolvePackageAttributes(ctx, product.ID),
			},
		}); err != nil {
			log.Printf("mercadolibre update: product %d — error updating listing %s: %v", product.ID, externalID, err)
			if firstErr == nil {
				firstErr = fmt.Errorf("error updating mercadolibre item %s for product %d: %w", externalID, product.ID, err)
			}
			continue
		}

		// A listing that was paused keeps whatever status MercadoLibre reports
		// now (it reactivates an out-of-stock one by itself); one that stays
		// paused is recorded as user-paused so it is never reactivated by us.
		nextStatus, nextPausedReason := mercadoLibreMapStatusSynced, ""
		switch {
		case isPaused:
			live, subStatus, _ := s.liveListingState(ctx, accessToken, externalID, listing.Status)
			nextStatus = live
			nextPausedReason = pausedReasonFor(live, derefString(listing.PausedReason), subStatus)
		case qtyAvailable <= 0:
			nextStatus, nextPausedReason = s.stateAfterZeroStockPush(ctx, accessToken, externalID)
		}

		if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
			ProductID:          product.ID,
			ConnectionID:       listing.ConnectionID,
			VehicleFitmentID:   listing.VehicleFitmentID,
			ListingTitle:       derefString(listing.ListingTitle),
			ExternalID:         externalID,
			ExternalCategoryID: derefString(listing.ExternalCategoryID),
			Status:             nextStatus,
			PausedReason:       nextPausedReason,
			ActorID:            systemMercadoLibreSyncActorID,
		}); err != nil {
			log.Printf("mercadolibre update: product %d — error recording update for listing %s: %v", product.ID, externalID, err)
			if firstErr == nil {
				firstErr = fmt.Errorf("error recording channel product map update for product %d (listing %s): %w", product.ID, externalID, err)
			}
			continue
		}

		log.Printf("mercadolibre update: product %d — listing %s updated", product.ID, externalID)
		outcome.UpdatedExternalIDs = append(outcome.UpdatedExternalIDs, externalID)
	}

	if firstErr != nil {
		return nil, firstErr
	}

	return outcome, nil
}

// resolvePackageAttributes returns the SELLER_PACKAGE_* attributes for
// productID's current ecom_product_dimensions row: weight converted from kg
// to grams and length/width/height passed through as cm (the shared cm/kg
// convention every ecom_product_dimensions value is uploaded in — see
// product_media.BulkUpsertDimensions). Diameter isn't part of MercadoLibre's
// package attributes and is never read here. Falls back to the generic
// mercadoLibreItemPackageSide/Weight defaults when productID has no
// dimensions row yet, mirroring resolveDimensions' fallback for Odoo.
func (s *MercadoLibreProductSyncService) resolvePackageAttributes(ctx context.Context, productID int64) []mercadoLibreInfra.ItemAttribute {
	fallback := []mercadoLibreInfra.ItemAttribute{
		{ID: "SELLER_PACKAGE_HEIGHT", ValueName: mercadoLibreItemPackageSide},
		{ID: "SELLER_PACKAGE_LENGTH", ValueName: mercadoLibreItemPackageSide},
		{ID: "SELLER_PACKAGE_WEIGHT", ValueName: mercadoLibreItemPackageWeight},
		{ID: "SELLER_PACKAGE_WIDTH", ValueName: mercadoLibreItemPackageSide},
	}

	dimensions, err := s.productDimensionsRepository.FindByProductID(ctx, productID)
	if err != nil {
		return fallback
	}

	return []mercadoLibreInfra.ItemAttribute{
		{ID: "SELLER_PACKAGE_HEIGHT", ValueName: formatPackageCM(dimensions.Height)},
		{ID: "SELLER_PACKAGE_LENGTH", ValueName: formatPackageCM(dimensions.Length)},
		{ID: "SELLER_PACKAGE_WEIGHT", ValueName: formatPackageGrams(dimensions.Weight)},
		{ID: "SELLER_PACKAGE_WIDTH", ValueName: formatPackageCM(dimensions.Width)},
	}
}

// formatPackageCM renders an ecom_product_dimensions cm value (e.g. "12.50")
// as MercadoLibre's "<value> cm" package attribute format. MercadoLibre only
// accepts integers for these attributes — sending a decimal (its own
// stored precision) is rejected with item.attribute.invalid.format.seller.
// package.dimensions — so the value is rounded to the nearest whole
// centimeter and floored at 1 (0 cm isn't a valid package side). Falls back
// to the generic package side default when raw fails to parse.
func formatPackageCM(raw string) string {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return mercadoLibreItemPackageSide
	}
	return strconv.FormatFloat(roundPackageValue(value), 'f', 0, 64) + " cm"
}

// formatPackageGrams converts an ecom_product_dimensions weight value (kg)
// into MercadoLibre's "<value> g" package attribute format, rounded to the
// nearest whole gram and floored at 1 for the same integer-only reason as
// formatPackageCM. Falls back to the generic package weight default when
// raw fails to parse.
func formatPackageGrams(raw string) string {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return mercadoLibreItemPackageWeight
	}
	return strconv.FormatFloat(roundPackageValue(value*1000), 'f', 0, 64) + " g"
}

// roundPackageValue rounds to the nearest integer and floors at 1, since
// MercadoLibre rejects both non-integer and zero/negative package
// dimensions/weight.
func roundPackageValue(value float64) float64 {
	rounded := math.Round(value)
	if rounded < 1 {
		return 1
	}
	return rounded
}

// createNewItem resolves brand/images, predicts a category from listingName
// + brand name, creates a brand new listing with the full payload, and
// records it in ecom_channel_product_map against vehicleFitmentID. Images
// are loaded from imageSourceProductID rather than product.ID: normally the
// same product, but channel_listings can point this at a different product
// in product's succession chain (ecom_part_number_supersessions) when
// product itself has no cover image of its own.
func (s *MercadoLibreProductSyncService) createNewItem(
	ctx context.Context,
	product *mysqlInfra.ProductDTO,
	connectionID int64,
	listingName string,
	vehicleFitmentID *int64,
	accessToken string,
	finalPrice float64,
	qtyAvailable int,
	imageSourceProductID int64,
	officialStoreID *int64,
	compatDump []mercadoLibreInfra.DomainDumpEntry,
) (string, []string, []string, error) {
	log.Printf("mercadolibre upload: product %d — resolving brand", product.ID)
	if product.BrandID == nil {
		return "", nil, nil, fmt.Errorf("product %d has no brand", product.ID)
	}

	brand, err := s.brandsRepository.FindByID(ctx, *product.BrandID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrBrandNotFound) {
			return "", nil, nil, fmt.Errorf("brand %d not found for product %d", *product.BrandID, product.ID)
		}
		return "", nil, nil, fmt.Errorf("error loading brand for product %d: %w", product.ID, err)
	}
	log.Printf("mercadolibre upload: product %d — brand resolved: %s", product.ID, brand.Name)

	officialStoreID = resolveOfficialStoreID(product.BrandID, officialStoreID)
	if officialStoreID != nil {
		log.Printf("mercadolibre upload: product %d — official_store_id=%d", product.ID, *officialStoreID)
	} else {
		log.Printf("mercadolibre upload: product %d — no official store", product.ID)
	}

	log.Printf("mercadolibre upload: product %d — loading images (source product %d)", product.ID, imageSourceProductID)
	images, err := s.productImagesRepository.FindAllByProductID(ctx, imageSourceProductID)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error loading images for product %d: %w", imageSourceProductID, err)
	}
	if len(images) == 0 {
		return "", nil, nil, fmt.Errorf("product %d has no images (image source product %d)", product.ID, imageSourceProductID)
	}
	log.Printf("mercadolibre upload: product %d — %d image(s) found, resolving file urls", product.ID, len(images))

	pictures := make([]mercadoLibreInfra.ItemPicture, 0, len(images))
	for _, image := range images {
		file, err := s.filesRepository.FindByID(ctx, image.FileID)
		if err != nil {
			return "", nil, nil, fmt.Errorf("error loading file %d for product %d: %w", image.FileID, product.ID, err)
		}
		pictures = append(pictures, mercadoLibreInfra.ItemPicture{Source: file.Path})
	}
	log.Printf("mercadolibre upload: product %d — pictures ready", product.ID)

	query := strings.TrimSpace(listingName + " " + brand.Name)
	externalCategoryID, err := s.resolveExternalCategoryID(ctx, product, connectionID, query)
	if err != nil {
		return "", nil, nil, err
	}

	attributes := []mercadoLibreInfra.ItemAttribute{
		{ID: "BRAND", ValueName: brand.Name},
		{ID: "PART_NUMBER", ValueName: product.PartNumber},
		{ID: "ITEM_CONDITION", ValueID: mercadoLibreItemConditionValue},
		{ID: "MODEL", ValueName: product.PartNumber},
		{ID: "SELLER_SKU", ValueName: product.SKU},
	}
	attributes = append(attributes, s.resolvePackageAttributes(ctx, product.ID)...)

	customAttributes, missingRequiredAttributes, missingOptionalAttributes, err := s.resolveCustomAttributes(ctx, product, connectionID, externalCategoryID)
	if err != nil {
		return "", nil, nil, err
	}
	attributes = append(attributes, customAttributes...)
	attributes = s.alignSizeWithSizeChart(ctx, accessToken, product.ID, attributes)

	// Stop before the POST when a required custom attribute has no value (or
	// couldn't be provisioned): MercadoLibre rejects the item with
	// item.attributes.missing_required anyway, and failing here names exactly
	// which attributes to fill in (via the product's Atributos checklist or
	// POST /api/marketplaces/mercadolibre/product-attributes) instead of
	// surfacing MercadoLibre's opaque 400.
	if len(missingRequiredAttributes) > 0 {
		return "", missingRequiredAttributes, missingOptionalAttributes,
			fmt.Errorf("%w for category %s: %s", errMissingRequiredMercadoLibreAttributes, externalCategoryID, strings.Join(missingRequiredAttributes, ", "))
	}

	// Decide the publishing status up front: when the connection has
	// sync_zero_stock_as_paused on and this product has 0 qty + a cover
	// image, the listing is born paused (status "paused" on MercadoLibre;
	// paused_reason "zero_stock" on the local map so a later Refresh knows
	// it's eligible for automatic reactivation when stock comes back).
	// resolvePriceStockAndToken already enforced price > 0, and createNewItem
	// already enforced images + brand + category + required attributes above,
	// so by the time we're here the only variable left is qty.
	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}
	shouldPause, err := s.shouldPauseForZeroStock(ctx, connection, product.ID, qtyAvailable)
	if err != nil {
		return "", nil, nil, err
	}
	initialStatus := ""
	initialMapStatus := mercadoLibreMapStatusSynced
	initialPausedReason := ""
	if shouldPause {
		initialStatus = mercadoLibreStatusPaused
		initialMapStatus = mercadoLibreMapStatusPaused
		initialPausedReason = pausedReasonZeroStock
	}

	vals := mercadoLibreInfra.CreateItemVals{
		Price:             finalPrice,
		AvailableQuantity: qtyAvailable,
		CurrencyID:        mercadoLibreItemCurrencyID,
		Condition:         mercadoLibreItemCondition,
		BuyingMode:        mercadoLibreItemBuyingMode,
		ListingTypeID:     mercadoLibreItemListingTypeID,
		CategoryID:        externalCategoryID,
		OfficialStoreID:   officialStoreID,
		Status:            initialStatus,
		FamilyName:        mercadoLibreFamilyName(product.BrandID, listingName, brand.Name, product.PartNumber),
		Pictures:          pictures,
		Attributes:        attributes,
	}

	log.Printf("mercadolibre upload: product %d — calling POST /items (initial status=%q)", product.ID, initialStatus)
	created, err := s.itemsHandler.CreateItem(ctx, mercadoLibreInfra.CreateItemRequest{
		AccessToken: accessToken,
		Vals:        vals,
	})
	if err != nil {
		// MercadoLibre named attributes it requires but that the category's
		// attribute listing doesn't flag as required (conditional ones such as
		// AGE_GROUP on fashion categories, driven by SIZE_GRID_ID). Provision them
		// as required slots now so they appear in the product's attributes
		// checklist and are enforced up front on every later publish.
		var missingErr *mercadoLibreInfra.MissingAttributesError
		if errors.As(err, &missingErr) {
			learned, learnErr := s.registerLearnedRequiredAttributes(ctx, product, connectionID, externalCategoryID, missingErr.AttributeIDs, attributes)
			if learnErr != nil {
				log.Printf("mercadolibre upload: product %d — could not provision attributes %v demanded by mercadolibre: %v", product.ID, missingErr.AttributeIDs, learnErr)
			}
			if len(learned) > 0 {
				return "", learned, missingOptionalAttributes,
					fmt.Errorf("%w for category %s: %s (mercadolibre exige estos atributos aunque la categoría no los marque como requeridos; cárgalos en el checklist de Atributos del producto)",
						errMissingRequiredMercadoLibreAttributes, externalCategoryID, strings.Join(learned, ", "))
			}
		}
		return "", nil, nil, fmt.Errorf("error creating mercadolibre item for product %d: %w", product.ID, err)
	}
	log.Printf("mercadolibre upload: product %d — item created, externalId=%s, categoryId=%s", product.ID, created.ID, created.CategoryID)

	if _, err := s.syncCategoryMapping(ctx, product, connectionID, created.CategoryID); err != nil {
		return "", nil, nil, err
	}

	if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
		ProductID:          product.ID,
		ConnectionID:       connectionID,
		VehicleFitmentID:   vehicleFitmentID,
		ListingTitle:       listingName,
		ExternalID:         created.ID,
		ExternalCategoryID: created.CategoryID,
		Status:             initialMapStatus,
		PausedReason:       initialPausedReason,
		ActorID:            systemMercadoLibreSyncActorID,
	}); err != nil {
		return "", nil, nil, fmt.Errorf("error recording channel product map for product %d: %w", product.ID, err)
	}
	log.Printf("mercadolibre upload: product %d — channel product map saved", product.ID)

	if product.Description != nil && strings.TrimSpace(*product.Description) != "" {
		if err := s.itemsHandler.CreateItemDescription(ctx, mercadoLibreInfra.CreateItemDescriptionRequest{
			AccessToken: accessToken,
			ExternalID:  created.ID,
			PlainText:   *product.Description,
		}); err != nil {
			return "", nil, nil, fmt.Errorf("error creating mercadolibre item description for product %d (externalId=%s): %w", product.ID, created.ID, err)
		}
		log.Printf("mercadolibre upload: product %d — description created for externalId=%s", product.ID, created.ID)
	}

	// Report the product's vehicle compatibilities up front (when the category
	// supports them and we have data) so the listing doesn't get the
	// incomplete_compatibilities tag and wait for the daily
	// CompatibilitiesFixScheduler. Non-fatal: the item is already created and
	// recorded as synced; a failure here just leaves the scheduler to retry.
	if s.compatibilityService != nil {
		outcome, err := s.compatibilityService.PushForNewListing(ctx, accessToken, created.ID, product, compatDump)
		switch {
		case err != nil:
			log.Printf("mercadolibre upload: product %d — compatibilities push failed for externalId=%s: %v", product.ID, created.ID, err)
		case outcome.Error != "":
			log.Printf("mercadolibre upload: product %d — compatibilities push errored for externalId=%s: %s", product.ID, created.ID, outcome.Error)
		case outcome.Skipped:
			log.Printf("mercadolibre upload: product %d — compatibilities push skipped for externalId=%s: %s", product.ID, created.ID, outcome.SkipReason)
		default:
			log.Printf("mercadolibre upload: product %d — %d vehicle compatibilit(ies) reported at creation for externalId=%s", product.ID, outcome.CreatedCompatibilitiesCount, created.ID)
		}
	}

	return created.ID, missingRequiredAttributes, missingOptionalAttributes, nil
}

// resolveCustomAttributes provisions (via
// channelAttributeValuesService.ProvisionCategoryAttributes, reusing the same
// find-or-create chain /product-attributes/provision uses) every attribute
// MercadoLibre exposes for externalCategoryID — required and optional alike,
// so optional slots exist to fill in later for better listing exposure —
// then builds the ItemAttribute entries for the ones product already has a
// value for. system_field-sourced slots (BRAND, PART_NUMBER, MODEL,
// SELLER_SKU, SELLER_PACKAGE_*) are skipped here — createNewItem's caller
// already sends those directly from product/brand/ecom_product_dimensions
// data, so adding them again would just duplicate the same key. A
// custom_attribute slot with no ecom_product_attributes value yet — and a slot
// whose provisioning errored (e.g. a data-type conflict), which is otherwise
// unsendable — is left out of the payload and reported back in
// missingRequiredAttributes or missingOptionalAttributes instead (split by
// outcome.IsRequired, i.e. MercadoLibre's own Tags.Required for that
// attribute). createNewItem then refuses to publish when
// missingRequiredAttributes is non-empty, since MercadoLibre would reject the
// item with item.attributes.missing_required anyway.
func (s *MercadoLibreProductSyncService) resolveCustomAttributes(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, externalCategoryID string) (attributes []mercadoLibreInfra.ItemAttribute, missingRequiredAttributes []string, missingOptionalAttributes []string, err error) {
	provisioned, err := s.channelAttributeValuesService.ProvisionCategoryAttributes(ctx, channelAttributeValuesApp.ProvisionCategoryAttributesInput{
		SKU:          product.SKU,
		CategoryID:   externalCategoryID,
		ConnectionID: &connectionID,
		ActorID:      systemMercadoLibreSyncActorID,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error provisioning attributes for category %s: %w", externalCategoryID, err)
	}

	for _, outcome := range provisioned.Results {
		if outcome.Skipped || outcome.SourceType == "system_field" {
			continue
		}

		// A slot that didn't resolve to a usable custom_attribute (provisioning
		// errored — e.g. ErrAttributeDataTypeConflict) can't be sent. Don't drop
		// it silently: if MercadoLibre marks it required, report it so the
		// publish is blocked with a message that names it, instead of surfacing
		// MercadoLibre's opaque 400.
		if outcome.SourceType != "custom_attribute" || outcome.AttributeID == nil {
			log.Printf("mercadolibre upload: product %d — attribute %s could not be provisioned (category %s): %s", product.ID, outcome.ExternalKey, externalCategoryID, outcome.Error)
			if outcome.IsRequired {
				missingRequiredAttributes = append(missingRequiredAttributes, outcome.ExternalKey)
			}
			continue
		}

		value, err := s.productAttributesRepository.FindByProductAndAttribute(ctx, product.ID, *outcome.AttributeID)
		if err != nil {
			if errors.Is(err, mysqlInfra.ErrProductAttributeNotFound) {
				if outcome.IsRequired {
					missingRequiredAttributes = append(missingRequiredAttributes, outcome.ExternalKey)
				} else {
					missingOptionalAttributes = append(missingOptionalAttributes, outcome.ExternalKey)
				}
				continue
			}
			return nil, nil, nil, fmt.Errorf("error loading product attribute %s for product %d: %w", outcome.ExternalKey, product.ID, err)
		}

		formatted, isValueID, ok := s.formatProductAttributeValue(ctx, value)
		if !ok {
			if outcome.IsRequired {
				missingRequiredAttributes = append(missingRequiredAttributes, outcome.ExternalKey)
			} else {
				missingOptionalAttributes = append(missingOptionalAttributes, outcome.ExternalKey)
			}
			continue
		}

		item := mercadoLibreInfra.ItemAttribute{ID: outcome.ExternalKey}
		if isValueID {
			item.ValueID = formatted
		} else {
			item.ValueName = formatted
		}
		attributes = append(attributes, item)
	}

	return attributes, missingRequiredAttributes, missingOptionalAttributes, nil
}

// alignSizeWithSizeChart makes the item's SIZE agree with the size chart row it
// points to. When attributes carry SIZE_GRID_ID and SIZE_GRID_ROW_ID, the chart
// (GET /catalog/charts/{id}) is read and SIZE is sent by name with the row's own
// SIZE value, replacing whatever the product had stored: MercadoLibre rejects
// the item with invalid.fashion_grid.size.values when the two differ, and the
// stored enum option (a category-wide list, e.g. "G") need not be the one the
// seller's chart uses for that row. Best effort — if the chart can't be read or
// the row isn't found, attributes are returned unchanged and MercadoLibre's own
// validation reports the problem.
func (s *MercadoLibreProductSyncService) alignSizeWithSizeChart(ctx context.Context, accessToken string, productID int64, attributes []mercadoLibreInfra.ItemAttribute) []mercadoLibreInfra.ItemAttribute {
	var chartID, rowID string
	sizeIndex := -1
	for i, attr := range attributes {
		switch attr.ID {
		case "SIZE_GRID_ID":
			chartID = strings.TrimSpace(attr.ValueName)
		case "SIZE_GRID_ROW_ID":
			rowID = strings.TrimSpace(attr.ValueName)
		case "SIZE":
			sizeIndex = i
		}
	}
	if chartID == "" || rowID == "" {
		return attributes
	}

	size, found, err := s.itemsHandler.GetSizeChartRowSize(ctx, accessToken, chartID, rowID)
	if err != nil {
		log.Printf("mercadolibre upload: product %d — could not read size chart %s: %v", productID, chartID, err)
		return attributes
	}
	if !found {
		log.Printf("mercadolibre upload: product %d — size chart %s has no row %s with a SIZE value; leaving SIZE as stored", productID, chartID, rowID)
		return attributes
	}

	aligned := mercadoLibreInfra.ItemAttribute{ID: "SIZE", ValueName: size}
	if sizeIndex >= 0 {
		log.Printf("mercadolibre upload: product %d — SIZE taken from size chart row %s: %q (was %+v)", productID, rowID, size, attributes[sizeIndex])
		attributes[sizeIndex] = aligned
		return attributes
	}
	log.Printf("mercadolibre upload: product %d — SIZE added from size chart row %s: %q", productID, rowID, size)
	return append(attributes, aligned)
}

// registerLearnedRequiredAttributes provisions, as required slots scoped to the
// product's category, the attribute ids MercadoLibre rejected a POST /items
// for (see mercadoLibreInfra.MissingAttributesError) and returns the ones that
// still need a value — i.e. those not already present in sent. Provisioning
// persists is_required, so later publishes enforce them before the POST (see
// channel_attribute_values.Service.withExtraRequiredAttributes).
func (s *MercadoLibreProductSyncService) registerLearnedRequiredAttributes(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, externalCategoryID string, ids []string, sent []mercadoLibreInfra.ItemAttribute) ([]string, error) {
	alreadySent := make(map[string]bool, len(sent))
	for _, attr := range sent {
		alreadySent[attr.ID] = true
	}

	var pending []string
	for _, id := range ids {
		if !alreadySent[id] {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}

	if _, err := s.channelAttributeValuesService.ProvisionCategoryAttributes(ctx, channelAttributeValuesApp.ProvisionCategoryAttributesInput{
		SKU:                       product.SKU,
		CategoryID:                externalCategoryID,
		ConnectionID:              &connectionID,
		ActorID:                   systemMercadoLibreSyncActorID,
		ExtraRequiredAttributeIDs: pending,
	}); err != nil {
		return nil, err
	}

	return pending, nil
}

// formatProductAttributeValue renders whichever typed column value has set
// (matching its attribute's data_type — see attributes.valueMatchesDataType)
// as the plain string MercadoLibre expects, plus whether that string is a
// value_id (true) or a value_name (true means the caller must set
// ItemAttribute.ValueID instead of ValueName — see resolveCustomAttributes).
// Only an enum value resolved to an option provisioned from MercadoLibre's
// own closed list (ecom_attribute_options.external_value_id set — see
// provisionAttributeOptions) is ever a value_id; every other type, and a
// free-text enum option with no external_value_id (created before this
// attribute was list-provisioned, or through the plain CRUD endpoint), is
// sent as value_name same as before. ok is false when value has no usable
// content (e.g. an empty ValueText, or an OptionID that no longer resolves)
// — resolveCustomAttributes treats that the same as no value at all.
func (s *MercadoLibreProductSyncService) formatProductAttributeValue(ctx context.Context, value *mysqlInfra.ProductAttributeDTO) (formatted string, isValueID bool, ok bool) {
	switch {
	case value.ValueText != nil:
		text := strings.TrimSpace(*value.ValueText)
		return text, false, text != ""
	case value.ValueNumber != nil:
		return strconv.FormatFloat(*value.ValueNumber, 'f', -1, 64), false, true
	case value.ValueBool != nil:
		return formatMercadoLibreBoolean(*value.ValueBool), false, true
	case value.ValueDate != nil:
		return value.ValueDate.Format(time.DateOnly), false, true
	case value.OptionID != nil:
		option, err := s.attributeOptionsRepository.FindByID(ctx, *value.OptionID)
		if err != nil {
			return "", false, false
		}
		if option.ExternalValueID != nil && strings.TrimSpace(*option.ExternalValueID) != "" {
			return *option.ExternalValueID, true, true
		}
		return option.Value, false, true
	default:
		return "", false, false
	}
}

// formatMercadoLibreBoolean renders value as the value_name MercadoLibre's
// item-attribute validation actually accepts for a boolean attribute — Go's
// own "true"/"false" (strconv.FormatBool) is rejected with
// invalid.item.attribute.values, matching parseMercadoLibreBoolean's own
// accepted spelling on the read side.
func formatMercadoLibreBoolean(value bool) string {
	if value {
		return "Sí"
	}
	return "No"
}

// resolveExternalCategoryID returns the MercadoLibre category id to list
// product under. It first checks for a per-(product, connectionID) category
// picked in the "Sincronización" tab before this product had any listing on
// connectionID (ecom_channel_product_category_selection — see ADR 0005),
// returning that directly when present. Deliberately does NOT fall back to
// ecom_channel_category_map (the local-category-level mapping): that map is
// keyed only by (local category, connection), so reusing it here is exactly
// the bug ADR 0005 fixes — once any product under a shared local category
// (e.g. "Frenos") resolved to some ML category, every other product under
// that same local category would silently inherit it too, even a wrong one
// (e.g. balatas getting listed under "Frenos"). With no selection on record,
// query is always sent to the predictor and its best match is used — this
// covers the automated discovery/queue publish path (workers.MarketplaceWorker),
// which never goes through the manual picker.
func (s *MercadoLibreProductSyncService) resolveExternalCategoryID(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, query string) (string, error) {
	selection, err := s.categorySelectionRepository.FindByProductAndConnection(ctx, product.ID, connectionID)
	if err != nil && !errors.Is(err, mysqlInfra.ErrChannelProductCategorySelectionNotFound) {
		return "", fmt.Errorf("error loading category selection for product %d: %w", product.ID, err)
	}
	if selection != nil {
		log.Printf("mercadolibre upload: product %d — using category %s selected for connection %d, skipping category predictor", product.ID, selection.ExternalCategoryID, connectionID)
		return selection.ExternalCategoryID, nil
	}

	log.Printf("mercadolibre upload: product %d — calling category predictor (query=%q)", product.ID, query)
	predictorResult, err := s.categoryPredictorService.PredictCategories(ctx, connectionID, query, "", mercadoLibreCategoryPredictLimit)
	if err != nil {
		return "", fmt.Errorf("error predicting category for product %d: %w", product.ID, err)
	}
	if len(predictorResult.Predictions) == 0 {
		return "", fmt.Errorf("no category prediction for product %d (query %q)", product.ID, query)
	}
	bestPrediction := predictorResult.Predictions[0]
	log.Printf("mercadolibre upload: product %d — category resolved: %s (%s)", product.ID, bestPrediction.CategoryID, bestPrediction.CategoryName)

	return bestPrediction.CategoryID, nil
}

// syncCategoryMapping ensures externalCategoryID (MercadoLibre's own
// category id, as returned by item creation) has a local ecom_categories
// hierarchy and ecom_channel_category_map row for connectionID — replicating
// MercadoLibre's own category tree the first time this external category is
// seen for this connection — then assigns that hierarchy's leaf category to
// product only when product has no category yet. ecom_products.category_id
// is a single column shared by every channel (Odoo, MercadoLibre, etc.), so a
// product that already has a category — curated manually, assigned by
// another channel, or by a previous MercadoLibre publish — is never
// reassigned here just because THIS connection didn't have it mapped yet:
// doing so would silently move the product away from a category some other
// connection's ecom_channel_category_map row still points at. The
// channel_category_map link for externalCategoryID is still recorded (via
// EnsureLocalCategory above) regardless, so category prediction keeps
// working; it just doesn't get written back onto the product.
// The returned int64 is EnsureLocalCategory's leaf ecom_categories.id for
// externalCategoryID regardless of which branch returns it — including the
// "product already has a category" early return — so callers that only care
// about the local category id (see RefreshChannelProductMapStatusAndCategory)
// don't need to re-derive it themselves.
func (s *MercadoLibreProductSyncService) syncCategoryMapping(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, externalCategoryID string) (int64, error) {
	if strings.TrimSpace(externalCategoryID) == "" {
		return 0, nil
	}

	leafCategoryID, err := s.categoryPredictorService.EnsureLocalCategory(ctx, connectionID, externalCategoryID, systemMercadoLibreSyncActorID)
	if err != nil {
		return 0, fmt.Errorf("error ensuring local category for external category %q: %w", externalCategoryID, err)
	}

	if product.CategoryID != nil {
		return leafCategoryID, nil
	}

	if err := s.productRepository.UpdateCategoryID(ctx, product.ID, leafCategoryID, systemMercadoLibreSyncActorID); err != nil {
		return leafCategoryID, fmt.Errorf("error assigning category %d to product %d: %w", leafCategoryID, product.ID, err)
	}

	// publishReady reuses this same product pointer across every vehicle
	// compatibility of one publish batch; without updating it here,
	// resolveExternalCategoryID would keep seeing a nil CategoryID on later
	// iterations and call the MercadoLibre predictor again for each one.
	product.CategoryID = &leafCategoryID

	return leafCategoryID, nil
}

// UpdatePricesStockInput carries the skus whose already-listed MercadoLibre
// items should have their price/stock refreshed.
type UpdatePricesStockInput struct {
	ConnectionID int64
	SKUs         []string
}

// UpdatePricesStockResultItem reports the outcome for a single sku. A batch
// never fails wholesale on one bad sku.
type UpdatePricesStockResultItem struct {
	SKU                string   `json:"sku"`
	Success            bool     `json:"success"`
	UpdatedExternalIDs []string `json:"updatedExternalIds,omitempty"`
	SkippedExternalIDs []string `json:"skippedExternalIds,omitempty"`
	Error              string   `json:"error,omitempty"`
}

type UpdatePricesStockResult struct {
	Results []UpdatePricesStockResultItem `json:"results"`
}

// UpdatePricesAndStock refreshes price/stock on every existing MercadoLibre
// listing for each sku on input.ConnectionID — every row already recorded
// for that (product, connection) pair in ecom_channel_product_map — without
// creating anything new. Skus with no existing listing on that connection
// are reported as errors rather than silently creating one (use Upload for
// that). Listings that are under_review or paused are left untouched.
func (s *MercadoLibreProductSyncService) UpdatePricesAndStock(ctx context.Context, input UpdatePricesStockInput) (*UpdatePricesStockResult, error) {
	if input.ConnectionID <= 0 || len(input.SKUs) == 0 {
		return nil, ErrEmptyMercadoLibreUpdate
	}

	log.Printf("mercadolibre update: starting batch of %d sku(s) for connection %d", len(input.SKUs), input.ConnectionID)

	results := make([]UpdatePricesStockResultItem, 0, len(input.SKUs))

	for i, rawSKU := range input.SKUs {
		sku := strings.TrimSpace(rawSKU)
		result := UpdatePricesStockResultItem{SKU: sku}
		step := fmt.Sprintf("[%d/%d sku=%q]", i+1, len(input.SKUs), sku)

		log.Printf("mercadolibre update: %s starting", step)

		if sku == "" {
			log.Printf("mercadolibre update: %s skipped, sku is required", step)
			result.Error = "sku is required"
			results = append(results, result)
			continue
		}

		product, err := s.productRepository.FindBySKU(ctx, sku)
		if err != nil {
			if errors.Is(err, mysqlInfra.ErrProductNotFound) {
				log.Printf("mercadolibre update: %s product not found", step)
				result.Error = "product not found for sku"
				results = append(results, result)
				continue
			}
			return nil, fmt.Errorf("error looking up product by sku %q: %w", sku, err)
		}

		existingListings, err := s.channelProductMapRepository.FindAllByProductAndConnection(ctx, product.ID, input.ConnectionID)
		if err != nil {
			return nil, fmt.Errorf("error loading channel product map for product %d: %w", product.ID, err)
		}
		if len(existingListings) == 0 {
			log.Printf("mercadolibre update: %s product %d has no existing listing on connection %d", step, product.ID, input.ConnectionID)
			result.Error = "product has no existing mercadolibre listing on this connection"
			results = append(results, result)
			continue
		}

		finalPrice, qtyAvailable, accessToken, err := s.resolvePriceStockAndToken(ctx, product.ID, product.SKU, product.BrandID, input.ConnectionID)
		if err != nil {
			log.Printf("mercadolibre update: %s failed: %v", step, err)
			result.Error = err.Error()
			results = append(results, result)
			continue
		}

		outcome, err := s.updateExistingListings(ctx, product, existingListings, accessToken, finalPrice, qtyAvailable)
		if err != nil {
			log.Printf("mercadolibre update: %s failed: %v", step, err)
			result.Error = err.Error()
			results = append(results, result)
			continue
		}

		log.Printf("mercadolibre update: %s done, updated=%v skipped=%v", step, outcome.UpdatedExternalIDs, outcome.SkippedExternalIDs)
		result.Success = true
		result.UpdatedExternalIDs = outcome.UpdatedExternalIDs
		result.SkippedExternalIDs = outcome.SkippedExternalIDs
		results = append(results, result)
	}

	log.Printf("mercadolibre update: batch finished, %d result(s)", len(results))

	return &UpdatePricesStockResult{Results: results}, nil
}

func (s *MercadoLibreProductSyncService) sumAvailableStock(ctx context.Context, productID, connectionID int64) (int, error) {
	stocks, err := s.productStockRepository.FindByProductID(ctx, productID)
	if err != nil {
		return 0, err
	}
	return s.availableStock(ctx, productID, connectionID, stocks)
}

// availableStock es lo que se envía a connectionID: la existencia menos lo
// apartado.
func (s *MercadoLibreProductSyncService) availableStock(ctx context.Context, productID, connectionID int64, stocks []mysqlInfra.ProductStockDTO) (int, error) {
	total := physicalStock(stocks)
	if s.stockAvailability == nil {
		return total, nil
	}
	return s.stockAvailability.Available(ctx, productID, connectionID, total)
}

// SetStockAvailability resta lo apartado por ventas sin entregar (ADR 0014).
// Llamar antes de atender peticiones.
func (s *MercadoLibreProductSyncService) SetStockAvailability(availability domain.StockAvailability) {
	s.stockAvailability = availability
}

// PushStock implements channel_listings.StockPusher: price and stock only, never
// the title.
func (s *MercadoLibreProductSyncService) PushStock(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	return s.ResyncPriceStock(ctx, product, connectionID, listing)
}

// ChannelProductMapStatusResultItem reports the outcome of refreshing a
// single ecom_channel_product_map row's status from MercadoLibre.
type ChannelProductMapStatusResultItem struct {
	ProductID int64  `json:"productId"`
	SKU       string `json:"sku,omitempty"`
	// VehicleFitmentID mirrors ecom_channel_product_map.vehicle_fitment_id —
	// nil for a general listing, set for one specific vehicle compatibility
	// on a connection where allows_multiple_listings is true.
	VehicleFitmentID *int64 `json:"vehicleFitmentId,omitempty"`
	ExternalID       string `json:"externalId"`
	// PreviousStatus/Status are both ecom_channel_product_map's own status
	// vocabulary (see foldMercadoLibreStatus), not MercadoLibre's raw one —
	// Changed is true only when they differ, so a caller can tell "checked,
	// nothing moved" apart from "checked, updated" at a glance.
	PreviousStatus string `json:"previousStatus,omitempty"`
	Status         string `json:"status,omitempty"`
	Changed        bool   `json:"changed,omitempty"`
	Success        bool   `json:"success"`
	Error          string `json:"error,omitempty"`
}

type ChannelProductMapStatusResult struct {
	Results []ChannelProductMapStatusResultItem `json:"results"`
}

// RefreshChannelProductMapStatus queries MercadoLibre for the current status
// of every ecom_channel_product_map row recorded for connectionID — across
// every product, general listings and per-vehicle-fitment ones alike — and
// persists any change back into that row's status/last_synced_at (via
// ChannelProductMapRepository.UpdateStatus). This is the complement to
// RefreshListings/Refresh above: those only ever *push* a locally-detected
// price/stock change out to MercadoLibre and never re-check MercadoLibre's
// own state, so a listing paused or put under review directly on
// MercadoLibre (by the seller from its own site, or by MercadoLibre's policy
// enforcement) would otherwise go unnoticed here indefinitely — including
// Refresh continuing to see the stale local status and (not) skip it
// accordingly. Rows with no external_id yet (never successfully
// published) are skipped, same as RefreshListings' refreshOne.
func (s *MercadoLibreProductSyncService) RefreshChannelProductMapStatus(ctx context.Context, connectionID int64) (*ChannelProductMapStatusResult, error) {
	if connectionID <= 0 {
		return nil, ErrInvalidMercadoLibreConnection
	}

	listings, err := s.channelProductMapRepository.FindAllByConnectionID(ctx, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for connection %d: %w", connectionID, err)
	}

	type pendingListing struct {
		listing    mysqlInfra.ChannelProductMapDTO
		externalID string
		sku        string
	}

	pending := make([]pendingListing, 0, len(listings))
	externalIDs := make([]string, 0, len(listings))
	seen := make(map[string]bool, len(listings))

	for _, listing := range listings {
		externalID := derefString(listing.ExternalID)
		if externalID == "" {
			continue
		}

		sku := ""
		if product, err := s.productRepository.FindByID(ctx, listing.ProductID); err == nil {
			sku = product.SKU
		}

		pending = append(pending, pendingListing{listing: listing, externalID: externalID, sku: sku})
		if !seen[externalID] {
			seen[externalID] = true
			externalIDs = append(externalIDs, externalID)
		}
	}

	results := make([]ChannelProductMapStatusResultItem, 0, len(pending))

	if len(externalIDs) == 0 {
		return &ChannelProductMapStatusResult{Results: results}, nil
	}

	log.Printf("mercadolibre channel product map status refresh: connection %d — checking %d listing(s), %d distinct external id(s)", connectionID, len(pending), len(externalIDs))

	accessToken, err := s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error getting mercadolibre access token for connection %d: %w", connectionID, err)
	}

	statuses, err := s.itemsHandler.GetItemsStatus(ctx, accessToken, externalIDs)
	if err != nil {
		return nil, fmt.Errorf("error fetching mercadolibre item statuses: %w", err)
	}

	statusByExternalID := make(map[string]mercadoLibreInfra.ItemStatus, len(statuses))
	for _, itemStatus := range statuses {
		statusByExternalID[itemStatus.ID] = itemStatus
	}

	for _, item := range pending {
		result := ChannelProductMapStatusResultItem{
			ProductID:        item.listing.ProductID,
			SKU:              item.sku,
			VehicleFitmentID: item.listing.VehicleFitmentID,
			ExternalID:       item.externalID,
			PreviousStatus:   item.listing.Status,
		}

		itemStatus, ok := statusByExternalID[item.externalID]
		if !ok {
			result.Error = "status not returned by mercadolibre"
			results = append(results, result)
			continue
		}

		mappedStatus := foldMercadoLibreStatus(itemStatus.Status, itemStatus.SubStatus)
		result.Status = mappedStatus

		if mappedStatus == item.listing.Status {
			result.Success = true
			results = append(results, result)
			continue
		}

		// This path reflects MercadoLibre's own status back into the map (a
		// poll of the external listing); see pausedReasonFor for how a pause
		// is attributed.
		if err := s.channelProductMapRepository.ApplyMarketplaceState(ctx, item.listing.ID, mysqlInfra.MarketplaceStateInput{
			Status:       mappedStatus,
			PausedReason: pausedReasonFor(mappedStatus, derefString(item.listing.PausedReason), itemStatus.SubStatus),
			ActorID:      systemMercadoLibreSyncActorID,
		}); err != nil {
			result.Error = fmt.Sprintf("error saving status: %v", err)
			results = append(results, result)
			continue
		}

		result.Changed = true
		result.Success = true
		results = append(results, result)
	}

	log.Printf("mercadolibre channel product map status refresh: connection %d — done, %d result(s)", connectionID, len(results))

	return &ChannelProductMapStatusResult{Results: results}, nil
}

// ChannelProductMapSyncResultItem reports the outcome of reconciling a
// single ecom_channel_product_map row against MercadoLibre's current status
// and category (see RefreshChannelProductMapStatusAndCategory).
type ChannelProductMapSyncResultItem struct {
	ProductID        int64  `json:"productId"`
	SKU              string `json:"sku,omitempty"`
	VehicleFitmentID *int64 `json:"vehicleFitmentId,omitempty"`
	ExternalID       string `json:"externalId"`
	// PreviousStatus/Status follow ecom_channel_product_map's own status
	// vocabulary, same as ChannelProductMapStatusResultItem.
	PreviousStatus string `json:"previousStatus,omitempty"`
	Status         string `json:"status,omitempty"`
	StatusChanged  bool   `json:"statusChanged,omitempty"`
	// PreviousExternalCategoryID/ExternalCategoryID are MercadoLibre's own
	// category ids (ecom_channel_product_map.external_category_id), not local
	// ecom_categories ids.
	PreviousExternalCategoryID string `json:"previousExternalCategoryId,omitempty"`
	ExternalCategoryID         string `json:"externalCategoryId,omitempty"`
	CategoryChanged            bool   `json:"categoryChanged,omitempty"`
	// LocalCategoryID is the ecom_categories leaf id syncCategoryMapping
	// resolved/created for ExternalCategoryID — only set when CategoryChanged.
	LocalCategoryID int64  `json:"localCategoryId,omitempty"`
	Success         bool   `json:"success"`
	Error           string `json:"error,omitempty"`
}

type ChannelProductMapSyncResult struct {
	Results []ChannelProductMapSyncResultItem `json:"results"`
}

// RefreshChannelProductMapStatusAndCategory is
// RefreshChannelProductMapStatus plus category drift reconciliation:
// MercadoLibre is known to silently reclassify a listing into a different
// category over time (its own auto-categorization, policy enforcement,
// etc.), which otherwise goes unnoticed here indefinitely since nothing else
// re-checks a listing's category after publish. For every
// ecom_channel_product_map row on connectionID with an external id, this
// fetches MercadoLibre's current status and category_id in the same
// GET /items/bulk call RefreshChannelProductMapStatus uses, and:
//
//   - persists a changed status the same way (folded through
//     foldMercadoLibreStatus), and
//   - when the reported category_id no longer matches the row's own
//     external_category_id, runs the exact same category-provisioning
//     procedure a first-time listing creation uses (syncCategoryMapping,
//     which itself calls EnsureLocalCategory) to replicate whatever's missing
//     of MercadoLibre's category tree into ecom_categories and upsert
//     ecom_channel_category_map for it — reassigning the product's own
//     category only under the same condition syncCategoryMapping already
//     applies at publish time (product has no category yet at all).
//
// Either change is persisted back into the row via Upsert (title/external id
// passed through unchanged) so external_category_id keeps reflecting
// MercadoLibre's own state even on a run where the product's category
// itself wasn't reassigned. This is a separate, explicitly-invoked endpoint
// rather than folded into RefreshChannelProductMapStatus so it can be
// exercised on its own before anything schedules it automatically. Rows with
// no external_id yet (never successfully published) are skipped, same as
// RefreshChannelProductMapStatus.
func (s *MercadoLibreProductSyncService) RefreshChannelProductMapStatusAndCategory(ctx context.Context, connectionID int64) (*ChannelProductMapSyncResult, error) {
	if connectionID <= 0 {
		return nil, ErrInvalidMercadoLibreConnection
	}

	listings, err := s.channelProductMapRepository.FindAllByConnectionID(ctx, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error loading channel product map for connection %d: %w", connectionID, err)
	}

	type pendingListing struct {
		listing    mysqlInfra.ChannelProductMapDTO
		externalID string
		product    *mysqlInfra.ProductDTO
	}

	pending := make([]pendingListing, 0, len(listings))
	externalIDs := make([]string, 0, len(listings))
	seen := make(map[string]bool, len(listings))

	for _, listing := range listings {
		externalID := derefString(listing.ExternalID)
		if externalID == "" {
			continue
		}

		// product may end up nil (lookup failure) — still queued so its
		// result item can report the lookup error rather than being silently
		// dropped from the batch.
		product, _ := s.productRepository.FindByID(ctx, listing.ProductID)

		pending = append(pending, pendingListing{listing: listing, externalID: externalID, product: product})
		if !seen[externalID] {
			seen[externalID] = true
			externalIDs = append(externalIDs, externalID)
		}
	}

	results := make([]ChannelProductMapSyncResultItem, 0, len(pending))

	if len(externalIDs) == 0 {
		return &ChannelProductMapSyncResult{Results: results}, nil
	}

	log.Printf("mercadolibre channel product map status+category sync: connection %d — checking %d listing(s), %d distinct external id(s)", connectionID, len(pending), len(externalIDs))

	accessToken, err := s.tokenService.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error getting mercadolibre access token for connection %d: %w", connectionID, err)
	}

	statuses, err := s.itemsHandler.GetItemsStatus(ctx, accessToken, externalIDs)
	if err != nil {
		return nil, fmt.Errorf("error fetching mercadolibre item statuses: %w", err)
	}

	statusByExternalID := make(map[string]mercadoLibreInfra.ItemStatus, len(statuses))
	for _, itemStatus := range statuses {
		statusByExternalID[itemStatus.ID] = itemStatus
	}

	for _, item := range pending {
		sku := ""
		if item.product != nil {
			sku = item.product.SKU
		}

		result := ChannelProductMapSyncResultItem{
			ProductID:                  item.listing.ProductID,
			SKU:                        sku,
			VehicleFitmentID:           item.listing.VehicleFitmentID,
			ExternalID:                 item.externalID,
			PreviousStatus:             item.listing.Status,
			PreviousExternalCategoryID: derefString(item.listing.ExternalCategoryID),
		}

		itemStatus, ok := statusByExternalID[item.externalID]
		if !ok {
			result.Error = "status not returned by mercadolibre"
			results = append(results, result)
			continue
		}

		mappedStatus := foldMercadoLibreStatus(itemStatus.Status, itemStatus.SubStatus)
		result.Status = mappedStatus
		result.StatusChanged = mappedStatus != item.listing.Status

		remoteCategoryID := strings.TrimSpace(itemStatus.CategoryID)
		result.ExternalCategoryID = remoteCategoryID
		result.CategoryChanged = remoteCategoryID != "" && remoteCategoryID != result.PreviousExternalCategoryID

		if !result.StatusChanged && !result.CategoryChanged {
			result.Success = true
			results = append(results, result)
			continue
		}

		newExternalCategoryID := result.PreviousExternalCategoryID
		if result.CategoryChanged {
			if item.product == nil {
				result.Error = fmt.Sprintf("error loading product %d to sync category", item.listing.ProductID)
				results = append(results, result)
				continue
			}

			leafCategoryID, err := s.syncCategoryMapping(ctx, item.product, connectionID, remoteCategoryID)
			if err != nil {
				result.Error = err.Error()
				results = append(results, result)
				continue
			}
			result.LocalCategoryID = leafCategoryID
			newExternalCategoryID = remoteCategoryID
		}

		if err := s.channelProductMapRepository.ApplyMarketplaceState(ctx, item.listing.ID, mysqlInfra.MarketplaceStateInput{
			Status:             mappedStatus,
			PausedReason:       pausedReasonFor(mappedStatus, derefString(item.listing.PausedReason), itemStatus.SubStatus),
			ExternalCategoryID: newExternalCategoryID,
			ActorID:            systemMercadoLibreSyncActorID,
		}); err != nil {
			result.Error = fmt.Sprintf("error saving channel product map: %v", err)
			results = append(results, result)
			continue
		}

		result.Success = true
		results = append(results, result)
	}

	log.Printf("mercadolibre channel product map status+category sync: connection %d — done, %d result(s)", connectionID, len(results))

	return &ChannelProductMapSyncResult{Results: results}, nil
}
