package sync

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	channelListingsApp "core-orchestrator/internal/application/channel_listings"
	pricingApp "core-orchestrator/internal/application/pricing"
	odooInfra "core-orchestrator/internal/infrastructure/marketplace/odoo"
	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
	"core-orchestrator/internal/workers"
)

// systemOdooSyncActorID is recorded as the actor for ecom_channel_product_map
// writes made by this background flow, since there is no authenticated user
// behind an automated sync (mirrors product_image_import's systemImportUserID).
const systemOdooSyncActorID int64 = 1

// odooChannelCode is ecom_channels.code for Odoo — used to load the channel's
// custom-attribute vocabulary (ecom_channel_attributes) when building the
// website.sale.product.info rows. Mirrors the literal main.go registers the
// Publisher/Refresher under and channel_attribute_values.mercadoLibreChannelCode.
const odooChannelCode = "ODOO"

// odooProductInfoSequenceStep spaces out website.sale.product.info.sequence
// values (10, 20, 30…) so an admin can later slot a manual row between two
// synced ones in Odoo without renumbering.
const odooProductInfoSequenceStep = 10

// odooVehicleMachineTypeName is the machine.type every vehicle fitment is
// filed under in Odoo: vehicles have no type table in core-orchestrator (unlike
// ecom_equipment_types), so this fixed name — flagged is_vehicle, which makes
// the storefront require a year — stands in for it. See ADR 0006.
const odooVehicleMachineTypeName = "Vehículo"

// Prefixes of Fitment/FitmentBrand/FitmentType.EcomRef: the identifier of each
// record in core-orchestrator, stamped on the Odoo record so later syncs match
// it without relying on names.
const (
	odooBrandRefPrefix            = "brand:"
	odooEquipmentTypeRefPrefix    = "equipment_type:"
	odooVehicleFitmentRefPrefix   = "vehicle_fitment:"
	odooEquipmentFitmentRefPrefix = "equipment_fitment:"
)

const (
	odooProductType   = "consu"
	odooTaxID         = int64(19)
	odooDefaultWeight = 1.0
	odooDefaultVolume = 1.0
	odooSyncCurrency  = "MXN" // marketplace channels always receive prices in MXN
	odooSyncedStatus  = "synced"
	// odooPausedStatus is ecom_channel_product_map.status for an Odoo listing
	// whose product.template is visible on the storefront but has sale_ok=false
	// — our local equivalent of MercadoLibre's "paused". Mirrors the enum
	// values foldMercadoLibreStatus relies on; see
	// pausedReasonZeroStock for the paused_reason that gets stamped alongside.
	odooPausedStatus = "paused"

	// odooCM3PerM3 converts ecom_product_dimensions.volume — always stored in
	// cm³, since length/width/height are always uploaded in cm — into Odoo's
	// product.template volume field, which Odoo stores in m³.
	odooCM3PerM3 = 1_000_000.0
)

// odooRefreshPriceStockGateEnabled gates Refresh so it only calls out to Odoo
// when product's price or stock actually changed since listing.LastSyncedAt
// (priceOrStockChangedSince below) — see mercadoLibreRefreshPriceStockGateEnabled
// in sync_mercadolibre_products.go for the same gate on MercadoLibre's
// Refresh, toggled independently.
const odooRefreshPriceStockGateEnabled = true

// OdooProductSyncService creates and refreshes Odoo product.templates. It
// implements channel_listings.Publisher and channel_listings.Refresher
// (duck-typed: no import from that package is needed here) — Publish creates
// the template, Refresh pushes qty_available/list_price changes.
type OdooProductSyncService struct {
	// stockAvailability puede ser nil: se envía la existencia tal cual.
	stockAvailability domain.StockAvailability
	credentialsRepository        *mysqlInfra.ConnectionCredentialsRepository
	settingsRepository           *mysqlInfra.ConnectionSettingsRepository
	productRepository            *mysqlInfra.ProductRepository
	productPricesRepository      *mysqlInfra.ProductPricesRepository
	productStockRepository       *mysqlInfra.ProductStockRepository
	productDimensionsRepository  *mysqlInfra.ProductDimensionsRepository
	productImagesRepository      *mysqlInfra.ProductImagesRepository
	productVideosRepository      *mysqlInfra.ProductVideosRepository
	filesRepository              *mysqlInfra.FilesRepository
	currenciesRepository         *mysqlInfra.CurrenciesRepository
	categoriesRepository         *mysqlInfra.CategoriesRepository
	channelCategoryMapRepository *mysqlInfra.ChannelCategoryMapRepository
	channelConnectionRepository  *mysqlInfra.ChannelConnectionRepository
	channelProductMapRepository  *mysqlInfra.ChannelProductMapRepository
	// categorySelectionRepository resolves the per-connection category the
	// user picked in the "Sincronización" tab before this product had any
	// listing there (ADR 0005) — see resolveConnectionCategoryID.
	categorySelectionRepository *mysqlInfra.ChannelProductCategorySelectionRepository
	// channelRepository/channelAttributesRepository/channelAttributeMapRepository/
	// productAttributesRepository/attributeOptionsRepository back
	// resolveProductInfoEntries: reading the custom attributes the ODOO channel
	// exposes (ecom_channel_attributes with category_id NULL — see ADR 0004) and
	// whatever value the product already has for each, to push them into Odoo's
	// website.sale.product.info key/value model.
	channelRepository             *mysqlInfra.ChannelRepository
	channelAttributesRepository   *mysqlInfra.ChannelAttributesRepository
	channelAttributeMapRepository *mysqlInfra.ChannelAttributeMapRepository
	productAttributesRepository   *mysqlInfra.ProductAttributesRepository
	attributeOptionsRepository    *mysqlInfra.AttributeOptionsRepository
	// fitmentsRepository backs syncProductFitments: the machine/vehicle
	// compatibilities pushed to the website_vegusa module (ADR 0006).
	fitmentsRepository *mysqlInfra.ProductFitmentsExportRepository
	rateLimiter        *odooInfra.RateLimiter
	// httpClient downloads image files from wherever ecom_files.path points
	// (this integration's own storage, not Odoo) — see downloadImageAsBase64.
	httpClient *http.Client
	// odooAPIClient is handed to every odooInfra.NewClient(...) call in this
	// file instead of nil, so every Odoo API call (product.template create/
	// write, product.image create/search_read/unlink,
	// website.sale.product.info create/write/unlink) gets a longer timeout
	// than odooInfra.NewClient's own 15s default — Resync in particular can
	// chain several of these sequentially (update, search, unlink, N image
	// creates), and Odoo has been observed taking longer than 15s on a plain
	// product.image.unlink under load.
	odooAPIClient *http.Client
	// odooImagesAPIClient is the same but for product.image calls (search_read,
	// unlink, create): Odoo can take minutes to unlink a template's images
	// (attachment cleanup), well past odooAPIClient's 60s.
	odooImagesAPIClient    *http.Client
	formulaCalculator      *pricingApp.PricingFormulaCalculator
	effectivePriceResolver *pricingApp.EffectivePriceResolver
}

func NewOdooProductSyncService(
	credentialsRepository *mysqlInfra.ConnectionCredentialsRepository,
	settingsRepository *mysqlInfra.ConnectionSettingsRepository,
	productRepository *mysqlInfra.ProductRepository,
	productPricesRepository *mysqlInfra.ProductPricesRepository,
	productStockRepository *mysqlInfra.ProductStockRepository,
	productDimensionsRepository *mysqlInfra.ProductDimensionsRepository,
	productImagesRepository *mysqlInfra.ProductImagesRepository,
	productVideosRepository *mysqlInfra.ProductVideosRepository,
	filesRepository *mysqlInfra.FilesRepository,
	currenciesRepository *mysqlInfra.CurrenciesRepository,
	categoriesRepository *mysqlInfra.CategoriesRepository,
	channelCategoryMapRepository *mysqlInfra.ChannelCategoryMapRepository,
	channelConnectionRepository *mysqlInfra.ChannelConnectionRepository,
	channelProductMapRepository *mysqlInfra.ChannelProductMapRepository,
	categorySelectionRepository *mysqlInfra.ChannelProductCategorySelectionRepository,
	channelRepository *mysqlInfra.ChannelRepository,
	channelAttributesRepository *mysqlInfra.ChannelAttributesRepository,
	channelAttributeMapRepository *mysqlInfra.ChannelAttributeMapRepository,
	productAttributesRepository *mysqlInfra.ProductAttributesRepository,
	attributeOptionsRepository *mysqlInfra.AttributeOptionsRepository,
	fitmentsRepository *mysqlInfra.ProductFitmentsExportRepository,
	rateLimiter *odooInfra.RateLimiter,
	formulaCalculator *pricingApp.PricingFormulaCalculator,
	effectivePriceResolver *pricingApp.EffectivePriceResolver,
) *OdooProductSyncService {
	return &OdooProductSyncService{
		credentialsRepository:         credentialsRepository,
		settingsRepository:            settingsRepository,
		productRepository:             productRepository,
		productPricesRepository:       productPricesRepository,
		productStockRepository:        productStockRepository,
		productDimensionsRepository:   productDimensionsRepository,
		productImagesRepository:       productImagesRepository,
		productVideosRepository:       productVideosRepository,
		filesRepository:               filesRepository,
		currenciesRepository:          currenciesRepository,
		categoriesRepository:          categoriesRepository,
		channelCategoryMapRepository:  channelCategoryMapRepository,
		channelConnectionRepository:   channelConnectionRepository,
		channelProductMapRepository:   channelProductMapRepository,
		categorySelectionRepository:   categorySelectionRepository,
		channelRepository:             channelRepository,
		channelAttributesRepository:   channelAttributesRepository,
		channelAttributeMapRepository: channelAttributeMapRepository,
		productAttributesRepository:   productAttributesRepository,
		attributeOptionsRepository:    attributeOptionsRepository,
		fitmentsRepository:            fitmentsRepository,
		rateLimiter:                   rateLimiter,
		httpClient:                    &http.Client{Timeout: 20 * time.Second},
		odooAPIClient:                 &http.Client{Timeout: 60 * time.Second},
		odooImagesAPIClient:           &http.Client{Timeout: 240 * time.Second},
		formulaCalculator:             formulaCalculator,
		effectivePriceResolver:        effectivePriceResolver,
	}
}

// Publish implements channel_listings.Publisher (duck-typed: no import from
// that package is needed here) by creating a brand-new Odoo product.template
// for product titled title, against vehicleFitmentID, with images pulled
// from imageSourceProductID (product.ID itself, unless channel_listings
// resolved product's own cover image to be missing and borrowed one from
// another product in its succession chain — see
// channel_listings.resolveImageSource). It is independent from Sync/the
// ecom_channel_sync_queue worker flow above: it never checks
// ecom_channel_product_map for an existing row itself and never falls back
// to an update — the channel_listings orchestrator already decided this
// (product, connection, vehicleFitmentID) has no listing yet before calling
// Publish. officialStoreID is a MercadoLibre-only concept and is ignored
// here — it exists solely to satisfy channel_listings.Publisher's signature.
// The returned missingRequiredAttributes/missingOptionalAttributes list the
// ODOO channel's custom attributes (ecom_channel_attributes) the product has no
// value for; a non-empty missingRequiredAttributes also aborts the publish
// before the product.template is created (see create / ADR 0004).
func (s *OdooProductSyncService) Publish(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, title string, vehicleFitmentID *int64, imageSourceProductID int64, officialStoreID *int64) (string, []string, []string, error) {
	values, err := LoadOdooConnectionValues(ctx, s.credentialsRepository, s.settingsRepository, connectionID)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error loading odoo connection %d: %w", connectionID, err)
	}

	odooURL, ok := values["odoo_url"]
	if !ok || odooURL == "" {
		return "", nil, nil, fmt.Errorf("%w: odoo_url", ErrMissingOdooSettings)
	}
	apiKey, ok := values["apikey"]
	if !ok || apiKey == "" {
		return "", nil, nil, fmt.Errorf("%w: ApiKey", ErrMissingOdooCredentials)
	}
	database := values["x-odoo-database"]
	credentials := odooInfra.Credentials{APIKey: apiKey, Database: database}

	client := odooInfra.NewClient(s.odooAPIClient, odooURL, s.rateLimiter)
	productsHandler := odooInfra.NewProductsHandler(client)
	imagesHandler := odooInfra.NewImagesHandler(odooInfra.NewClient(s.odooImagesAPIClient, odooURL, s.rateLimiter))
	categoriesHandler := odooInfra.NewCategoriesHandler(client)
	productInfoHandler := odooInfra.NewProductInfoHandler(client)
	fitmentsHandler := odooInfra.NewFitmentsHandler(client)

	mxnCurrency, err := s.currenciesRepository.FindByCode(ctx, odooSyncCurrency)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error loading %s currency: %w", odooSyncCurrency, err)
	}

	basePrice, _, priceListID, err := s.effectivePriceResolver.ResolveInCurrency(ctx, product.ID, mxnCurrency.ID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrProductPriceNotFound) {
			return "", nil, nil, fmt.Errorf("no active price list entry for product %d", product.ID)
		}
		return "", nil, nil, fmt.Errorf("error loading effective price for product %d: %w", product.ID, err)
	}
	// El precio base (antes de la fórmula) debe existir y ser > 0: la fórmula puede
	// sumar montos fijos y dejar un precio final > 0 a partir de un base de 0.
	if basePrice <= 0 {
		return "", nil, nil, fmt.Errorf("el producto %d no tiene precio base (> 0) asignado; no se puede publicar: %w", product.ID, mysqlInfra.ErrProductPriceNotFound)
	}
	listPrice, err := s.formulaCalculator.CalculatePrice(ctx, product.BrandID, connectionID, priceListID, basePrice)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error calculating final price for product %d: %w", product.ID, err)
	}

	qtyAvailable, err := s.sumAvailableStock(ctx, product.ID, connectionID)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error summing stock for product %d: %w", product.ID, err)
	}

	return s.create(ctx, productsHandler, imagesHandler, categoriesHandler, productInfoHandler, fitmentsHandler, credentials, product, connectionID, title, vehicleFitmentID, listPrice, qtyAvailable, imageSourceProductID)
}

// Refresh implements channel_listings.Refresher (duck-typed: no import from
// that package is needed here) for an already-published Odoo listing. It
// only calls out to Odoo at all when product's effective price or total
// stock changed since listing.LastSyncedAt — comparing
// ecom_product_prices.updated_at / ecom_product_stock.last_sync_at against
// it, the same signal ecom_channel_product_map already carries for this
// purpose (see odooRefreshPriceStockGateEnabled) — and, when it does, sends
// only qty_available and list_price (see updatePriceAndStock /
// odooInfra.UpdateProductPriceStockVals): no name, weight/volume, or
// category. Those full-field pushes stay exclusive to Sync/update (the
// channel-agnostic queue path) — a plain refresh must never touch anything
// besides price and stock.
func (s *OdooProductSyncService) Refresh(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	externalIDStr := derefString(listing.ExternalID)
	if externalIDStr == "" {
		return false, nil
	}

	// Paused listings on the Odoo side mirror the MercadoLibre rule: the only
	// paused state the refresher is allowed to touch is one it wrote itself
	// (paused_reason='zero_stock') — any other paused row (admin override,
	// unknown reason) is left completely alone, including its sale_ok. A
	// listing paused for zero stock is handled further below after qty is
	// computed, so a stock recovery can reactivate it.
	isZeroStockPaused := listing.Status == odooPausedStatus && derefString(listing.PausedReason) == pausedReasonZeroStock
	if listing.Status == odooPausedStatus && !isZeroStockPaused {
		return false, nil
	}

	mxnCurrency, err := s.currenciesRepository.FindByCode(ctx, odooSyncCurrency)
	if err != nil {
		return false, fmt.Errorf("error loading %s currency: %w", odooSyncCurrency, err)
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

	if odooRefreshPriceStockGateEnabled && !forcedStockPush(ctx) && !priceOrStockChangedSince(priceUpdatedAt, stocks, listing.LastSyncedAt) {
		return false, nil
	}

	// Sin precio base (antes de la fórmula) no se sincroniza.
	if basePrice <= 0 {
		return false, nil
	}

	values, err := LoadOdooConnectionValues(ctx, s.credentialsRepository, s.settingsRepository, connectionID)
	if err != nil {
		return false, fmt.Errorf("error loading odoo connection %d: %w", connectionID, err)
	}

	odooURL, ok := values["odoo_url"]
	if !ok || odooURL == "" {
		return false, fmt.Errorf("%w: odoo_url", ErrMissingOdooSettings)
	}
	apiKey, ok := values["apikey"]
	if !ok || apiKey == "" {
		return false, fmt.Errorf("%w: ApiKey", ErrMissingOdooCredentials)
	}
	database := values["x-odoo-database"]
	credentials := odooInfra.Credentials{APIKey: apiKey, Database: database}

	client := odooInfra.NewClient(s.odooAPIClient, odooURL, s.rateLimiter)
	productsHandler := odooInfra.NewProductsHandler(client)

	listPrice, err := s.formulaCalculator.CalculatePrice(ctx, product.BrandID, connectionID, priceListID, basePrice)
	if err != nil {
		return false, fmt.Errorf("error calculating final price for product %d: %w", product.ID, err)
	}

	qtyAvailable, err := s.availableStock(ctx, product.ID, connectionID, stocks)
	if err != nil {
		return false, err
	}

	// If we paused this listing ourselves (zero_stock) and stock still hasn't
	// come back, there's nothing to send to Odoo — bail out without an API
	// call, same as the MercadoLibre refresh does.
	if isZeroStockPaused && qtyAvailable <= 0 {
		return false, nil
	}

	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return false, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}
	shouldPause, err := s.odooShouldPauseForZeroStock(ctx, connection, product.ID, qtyAvailable)
	if err != nil {
		return false, err
	}
	saleOK, nextMapStatus, nextPausedReason := resolveOdooZeroStockTransition(listing, shouldPause, qtyAvailable)

	if err := s.updatePriceAndStock(ctx, productsHandler, credentials, connectionID, listing, listPrice, qtyAvailable, saleOK, nextMapStatus, nextPausedReason); err != nil {
		return false, err
	}

	return true, nil
}

// Resync implements channel_listings.FullRefresher (duck-typed: no import
// from that package is needed here) for an already-published Odoo listing.
// Unlike Refresh, it always calls out (no price/stock-changed gate) and
// delegates to update — the full-field push (title, category, weight/
// volume, description, images, custom attributes) that already existed for
// the now-removed channel-agnostic Sync/queue flow, revived here instead of
// being duplicated. Odoo, unlike MercadoLibre, allows changing every one of
// these fields on an already-created product.template, so nothing here is
// held back the way MercadoLibre's Resync holds back title/category.
func (s *OdooProductSyncService) Resync(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	externalIDStr := derefString(listing.ExternalID)
	if externalIDStr == "" {
		return false, nil
	}

	// Un producto sin imagen de portada no se actualiza: Odoo lo tiene como "No
	// publicado" (publicar exige portada) y reescribirlo solo ensucia el
	// listado. Se reporta como omitido (la fila de la cola termina en done).
	images, err := s.productImagesRepository.FindAllByProductID(ctx, product.ID)
	if err != nil {
		return false, fmt.Errorf("error loading images for product %d: %w", product.ID, err)
	}
	if cover, _ := splitOdooImages(images); cover == nil {
		log.Printf("odoo resync: product %d (odoo template %s) has no cover image, skipped", product.ID, externalIDStr)
		return false, &odooResyncSkip{reason: "no se sincronizó: el producto no tiene imagen de portada"}
	}

	// Solo cuenta la categoría elegida para ESTA conexión (nunca la del producto
	// como respaldo) y debe estar ya mapeada a Odoo. Sin mapeo, update() la
	// crearía en Odoo (con todos sus ancestros), lo que tarda lo suficiente para
	// provocar un 504; esa creación solo ocurre al publicar.
	// En la actualización masiva (OmitMissingCategory) una categoría ausente o sin
	// mapeo no frena el resto: se actualiza el producto sin enviar la categoría.
	omitMissingCategory := channelListingsApp.ResyncOmitMissingCategory(ctx)
	omitCategory := false
	selection, err := s.categorySelectionRepository.FindByProductAndConnection(ctx, product.ID, connectionID)
	switch {
	case err != nil && errors.Is(err, mysqlInfra.ErrChannelProductCategorySelectionNotFound):
		if !omitMissingCategory {
			log.Printf("odoo resync: product %d (odoo template %s) has no category selected on connection %d, skipped", product.ID, externalIDStr, connectionID)
			return false, &odooResyncSkip{reason: "no se sincronizó: el producto no tiene categoría elegida para esta conexión (la categoría del producto no se usa)"}
		}
		log.Printf("odoo resync: product %d (odoo template %s) has no category selected on connection %d, category omitted", product.ID, externalIDStr, connectionID)
		omitCategory = true
	case err != nil:
		return false, fmt.Errorf("error loading category selection for product %d: %w", product.ID, err)
	default:
		if _, err := s.channelCategoryMapRepository.FindByCategoryAndConnection(ctx, selection.CategoryID, connectionID); err != nil {
			if errors.Is(err, mysqlInfra.ErrChannelCategoryMapNotFound) {
				if !omitMissingCategory {
					log.Printf("odoo resync: product %d (odoo template %s) — category %d is not mapped on connection %d, skipped", product.ID, externalIDStr, selection.CategoryID, connectionID)
					return false, &odooResyncSkip{reason: fmt.Sprintf("no se sincronizó: la categoría %d elegida para esta conexión no está mapeada a una categoría de Odoo", selection.CategoryID)}
				}
				log.Printf("odoo resync: product %d (odoo template %s) — category %d is not mapped on connection %d, category omitted", product.ID, externalIDStr, selection.CategoryID, connectionID)
				omitCategory = true
			} else {
				return false, fmt.Errorf("error loading channel category map for category %d: %w", selection.CategoryID, err)
			}
		}
	}
	if omitCategory {
		ctx = withOdooOmitCategory(ctx)
	}

	// The manual resync is mandatory: it is never skipped because of the
	// listing's status or its stock (zero stock, paused, ...). The only reason
	// not to push is a missing or zero price, checked right after the price is
	// calculated below.
	isZeroStockPaused := listing.Status == odooPausedStatus && derefString(listing.PausedReason) == pausedReasonZeroStock
	isUserPaused := listing.Status == odooPausedStatus && !isZeroStockPaused

	mxnCurrency, err := s.currenciesRepository.FindByCode(ctx, odooSyncCurrency)
	if err != nil {
		return false, fmt.Errorf("error loading %s currency: %w", odooSyncCurrency, err)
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

	// Sin precio base (antes de la fórmula) no se sincroniza.
	if basePrice <= 0 {
		return false, &odooResyncSkip{reason: "no se sincronizó: el producto no tiene precio base mayor a 0 en la lista de precios"}
	}

	values, err := LoadOdooConnectionValues(ctx, s.credentialsRepository, s.settingsRepository, connectionID)
	if err != nil {
		return false, fmt.Errorf("error loading odoo connection %d: %w", connectionID, err)
	}

	odooURL, ok := values["odoo_url"]
	if !ok || odooURL == "" {
		return false, fmt.Errorf("%w: odoo_url", ErrMissingOdooSettings)
	}
	apiKey, ok := values["apikey"]
	if !ok || apiKey == "" {
		return false, fmt.Errorf("%w: ApiKey", ErrMissingOdooCredentials)
	}
	database := values["x-odoo-database"]
	credentials := odooInfra.Credentials{APIKey: apiKey, Database: database}

	client := odooInfra.NewClient(s.odooAPIClient, odooURL, s.rateLimiter)
	productsHandler := odooInfra.NewProductsHandler(client)
	imagesHandler := odooInfra.NewImagesHandler(odooInfra.NewClient(s.odooImagesAPIClient, odooURL, s.rateLimiter))
	categoriesHandler := odooInfra.NewCategoriesHandler(client)
	productInfoHandler := odooInfra.NewProductInfoHandler(client)
	fitmentsHandler := odooInfra.NewFitmentsHandler(client)

	listPrice, err := s.formulaCalculator.CalculatePrice(ctx, product.BrandID, connectionID, priceListID, basePrice)
	if err != nil {
		return false, fmt.Errorf("error calculating final price for product %d: %w", product.ID, err)
	}
	if listPrice <= 0 {
		return false, &odooResyncSkip{reason: "no se sincronizó: el precio final calculado con la fórmula es 0 o menor"}
	}

	qtyAvailable, err := s.availableStock(ctx, product.ID, connectionID, stocks)
	if err != nil {
		return false, err
	}

	// Same zero-stock short-circuit + decision as Refresh. update() below
	// doesn't know about this toggle yet, so we route pure stock-state
	// transitions through updatePriceAndStock (same as Refresh) and let
	// update() handle the full-field push separately — update() still
	// re-writes the map row with status=synced at the end, but by then
	// updatePriceAndStock has already set the authoritative Odoo sale_ok
	// state and seeded any paused_reason=zero_stock we want to persist. On a
	// stock recovery, update()'s final map-row rewrite correctly settles on
	// status=synced; on a brand-new pause, we skip update() entirely so the
	// title/weight/category refresh doesn't erase the sale_ok=false we just
	// pushed. The caller (channel_listings.ResyncListings) still sees
	// (true, nil) and counts the row as resynced in either case.
	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return false, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}
	shouldPause, err := s.odooShouldPauseForZeroStock(ctx, connection, product.ID, qtyAvailable)
	if err != nil {
		return false, err
	}

	// Status the map row must end up with. update() always rewrites it as
	// synced, so a paused outcome is restored afterwards. A listing paused by
	// someone else keeps its status and sale_ok untouched, but still gets the
	// full-field push.
	var saleOK *bool
	nextMapStatus, nextPausedReason := odooSyncedStatus, ""
	if isUserPaused {
		nextMapStatus, nextPausedReason = odooPausedStatus, derefString(listing.PausedReason)
	} else {
		saleOK, nextMapStatus, nextPausedReason = resolveOdooZeroStockTransition(listing, shouldPause, qtyAvailable)
	}

	// Pause / reactivation changes Odoo's sale_ok, which update() does not send.
	if saleOK != nil {
		if err := s.updatePriceAndStock(ctx, productsHandler, credentials, connectionID, listing, listPrice, qtyAvailable, saleOK, nextMapStatus, nextPausedReason); err != nil {
			return false, err
		}
	}

	title := resolveOdooRefreshTitle(listing, product)

	updateErr := s.update(ctx, productsHandler, imagesHandler, categoriesHandler, productInfoHandler, fitmentsHandler, credentials, connectionID, product, listing, title, listPrice, qtyAvailable)

	// Restore the paused state even if update failed late (e.g. on the photos,
	// after it already rewrote the map row as synced).
	if nextMapStatus != odooSyncedStatus {
		if err := s.channelProductMapRepository.UpdateStatus(ctx, listing.ID, nextMapStatus, nextPausedReason); err != nil {
			return false, fmt.Errorf("error restoring %s status of channel product map for product %d: %w", nextMapStatus, product.ID, err)
		}
	}
	if updateErr != nil {
		return false, updateErr
	}

	return true, nil
}

// updatePriceAndStock pushes only qty_available/list_price to an
// already-published Odoo product.template (via
// odooInfra.UpdateProductPriceStock) — no name, weight/volume, or category —
// and records the refresh in ecom_channel_product_map, passing through
// listing_title/external_category_id unchanged since neither was touched on
// the Odoo side. Used exclusively by Refresh; see update below for the
// full-field version Sync uses.
func (s *OdooProductSyncService) updatePriceAndStock(
	ctx context.Context,
	productsHandler *odooInfra.ProductsHandler,
	credentials odooInfra.Credentials,
	connectionID int64,
	existingMap *mysqlInfra.ChannelProductMapDTO,
	listPrice, qtyAvailable float64,
	saleOK *bool,
	nextMapStatus, nextPausedReason string,
) error {
	productID := existingMap.ProductID
	externalIDStr := derefString(existingMap.ExternalID)

	externalID, err := strconv.ParseInt(strings.TrimSpace(externalIDStr), 10, 64)
	if err != nil {
		return fmt.Errorf("error parsing external id %q for product %d: %w", externalIDStr, productID, err)
	}

	if err := productsHandler.UpdateProductPriceStock(ctx, odooInfra.UpdateProductPriceStockRequest{
		Credentials: credentials,
		ExternalID:  externalID,
		Vals: odooInfra.UpdateProductPriceStockVals{
			QtyAvailable: qtyAvailable,
			ListPrice:    listPrice,
			SaleOK:       saleOK,
		},
	}); err != nil {
		return fmt.Errorf("error updating odoo product %d (local product %d): %w", externalID, productID, err)
	}

	if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
		ProductID:          productID,
		ConnectionID:       connectionID,
		VehicleFitmentID:   existingMap.VehicleFitmentID,
		ListingTitle:       derefString(existingMap.ListingTitle),
		ExternalID:         externalIDStr,
		ExternalCategoryID: derefString(existingMap.ExternalCategoryID),
		Status:             nextMapStatus,
		PausedReason:       nextPausedReason,
		ActorID:            systemOdooSyncActorID,
	}); err != nil {
		return fmt.Errorf("error recording channel product map for product %d: %w", productID, err)
	}

	return nil
}

// odooShouldPauseForZeroStock mirrors sync_mercadolibre_products.go's
// shouldPauseForZeroStock on the Odoo side: the connection must opt in, qty
// must be 0, and the product must have a cover image (ecom_product_images
// is_first = 1). The Odoo equivalent of a paused listing is a product.template
// kept visible on the storefront but marked sale_ok=false — Refresh/Resync
// flip that bit when this returns true.
func (s *OdooProductSyncService) odooShouldPauseForZeroStock(ctx context.Context, conn *mysqlInfra.ChannelConnectionDTO, productID int64, qtyAvailable float64) (bool, error) {
	if conn == nil || !conn.SyncZeroStockAsPaused || qtyAvailable > 0 {
		return false, nil
	}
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

// resolveOdooZeroStockTransition turns the current map row + the connection's
// toggle + the newly computed qty into the three values updatePriceAndStock
// (and the create path in Publish) need: the sale_ok override to send to
// Odoo (nil = leave the field alone), and the (status, paused_reason) pair
// to persist on ecom_channel_product_map. The four cases it handles:
//
//   - shouldPause && status != paused → pause (sale_ok=false; paused/zero_stock)
//   - status == paused with reason zero_stock && qty > 0 → reactivate (sale_ok=true; synced/"")
//   - status == paused with reason zero_stock && qty == 0 → keep paused, no change (nil; paused/zero_stock)
//   - every other case → no sale_ok change; status becomes synced
//
// A paused listing whose paused_reason is anything other than zero_stock
// (user, nil) is left completely alone, same as the MercadoLibre side —
// the caller is expected to detect that and skip updatePriceAndStock
// altogether. This function assumes it was called.
func resolveOdooZeroStockTransition(existingMap *mysqlInfra.ChannelProductMapDTO, shouldPause bool, qtyAvailable float64) (saleOK *bool, nextStatus, nextReason string) {
	isZeroStockPaused := existingMap.Status == odooPausedStatus && derefString(existingMap.PausedReason) == pausedReasonZeroStock
	trueVal, falseVal := true, false

	switch {
	case shouldPause && !isZeroStockPaused:
		return &falseVal, odooPausedStatus, pausedReasonZeroStock
	case isZeroStockPaused && qtyAvailable > 0:
		return &trueVal, odooSyncedStatus, ""
	case isZeroStockPaused && qtyAvailable <= 0:
		return nil, odooPausedStatus, pausedReasonZeroStock
	default:
		return nil, odooSyncedStatus, ""
	}
}

// update refreshes an already-synced product's stock, price, name (always
// sent together — see normalizeOdooTitle), weight/volume, and category per
// Odoo's product.template/write, and touches the map row's last_synced_at.
// Category is resolved via resolveOdooCategory — the same lookup-or-create
// chain a brand-new listing goes through in create — whenever product still
// has a local category (product.CategoryID != nil): a category with no
// ecom_channel_category_map row yet for connectionID is created in Odoo
// hierarchically (walking up every missing ancestor) before its id is sent
// here, so an already-published listing whose category was assigned or
// changed after it was first synced picks up the correct one on the next
// refresh instead of staying wired to whatever it had at publish time. A
// product with no local category at all leaves PublicCategIDs unset
// (omitempty), which Odoo's write leaves untouched rather than clearing it.
// existingMap's own listing_title/external_category_id are passed back
// through the Upsert unchanged (other than listing_title itself now being
// refreshed to title, and external_category_id when a category was
// resolved) instead of being left out and nulled — Upsert's UPDATE branch
// sets whatever it's given, so omitting a field here would blank it out.
func (s *OdooProductSyncService) update(
	ctx context.Context,
	productsHandler *odooInfra.ProductsHandler,
	imagesHandler *odooInfra.ImagesHandler,
	categoriesHandler *odooInfra.CategoriesHandler,
	productInfoHandler *odooInfra.ProductInfoHandler,
	fitmentsHandler *odooInfra.FitmentsHandler,
	credentials odooInfra.Credentials,
	connectionID int64,
	product *mysqlInfra.ProductDTO,
	existingMap *mysqlInfra.ChannelProductMapDTO,
	title string,
	listPrice, qtyAvailable float64,
) error {
	productID := existingMap.ProductID
	externalIDStr := derefString(existingMap.ExternalID)

	externalID, err := strconv.ParseInt(strings.TrimSpace(externalIDStr), 10, 64)
	if err != nil {
		return fmt.Errorf("error parsing external id %q for product %d: %w", externalIDStr, productID, err)
	}

	weight, volume := s.resolveDimensions(ctx, productID)

	// DescriptionEcommerce mirrors create's own rule: an empty
	// ecom_products.description clears the field in Odoo too (UpdateProductVals
	// sends it with no omitempty), rather than leaving a stale one behind.
	var descriptionEcommerce string
	if product.Description != nil && strings.TrimSpace(*product.Description) != "" {
		descriptionEcommerce = odooDescriptionHTML(*product.Description)
	}

	vals := odooInfra.UpdateProductVals{
		QtyAvailable:         qtyAvailable,
		ListPrice:            listPrice,
		Name:                 title,
		Weight:               weight,
		Volume:               volume,
		DescriptionEcommerce: descriptionEcommerce,
		DefaultCode:          strings.TrimSpace(product.PartNumber),
		VgSKU:                strings.TrimSpace(product.SKU),
		VgShortDescription:   odooShortDescription(product),
	}

	externalCategoryID := derefString(existingMap.ExternalCategoryID)
	var categoryID *int64
	if !odooOmitCategory(ctx) {
		var err error
		categoryID, err = s.resolveConnectionCategoryID(ctx, product, connectionID)
		if err != nil {
			return err
		}
	}
	if categoryID != nil {
		resolvedCategoryID, err := s.resolveOdooCategory(ctx, categoriesHandler, credentials, *categoryID, connectionID)
		if err != nil {
			return fmt.Errorf("error resolving odoo category for product %d: %w", productID, err)
		}
		vals.PublicCategIDs = odooInfra.X2ManyReplace(resolvedCategoryID)
		externalCategoryID = strconv.FormatInt(resolvedCategoryID, 10)
	}

	// Images are reloaded from product.ID's current ecom_product_images —
	// resync only ever targets a product's own already-published listing, so
	// there's no image-source borrowing to consider here (unlike create/
	// channel_listings.resolveImageSource). A missing cover image is left
	// alone (Image1920 stays unset — omitempty) rather than blanking out
	// whatever cover Odoo already has; extra images are always resynced when
	// there is a cover to key them to.
	images, err := s.productImagesRepository.FindAllByProductID(ctx, productID)
	if err != nil {
		return fmt.Errorf("error loading images for product %d: %w", productID, err)
	}

	coverImage, extraImages := splitOdooImages(images)

	// The cover goes in a write of its own (see below): its base64 payload made
	// the text write exceed the regular client's timeout.
	var coverImageBase64 string
	if coverImage != nil {
		var err error
		coverImageBase64, err = s.downloadImageAsBase64(ctx, coverImage.FileID)
		if err != nil {
			return fmt.Errorf("error downloading cover image for product %d: %w", productID, err)
		}
	}

	// Publish on the storefront only when the product is actually ready: cover
	// image, stock and a positive price. Otherwise is_published is left as is
	// (nil → omitted), so a resync never hides an already-visible product.
	if coverImage != nil && qtyAvailable > 0 && listPrice > 0 {
		published := true
		vals.IsPublished = &published
	}

	if err := productsHandler.UpdateProduct(ctx, odooInfra.UpdateProductRequest{
		Credentials: credentials,
		ExternalID:  externalID,
		Vals:        vals,
	}); err != nil {
		return fmt.Errorf("error updating odoo product %d (local product %d): %w", externalID, productID, err)
	}

	// Odoo already has the title and category: record them right away, before
	// the slower steps below, so a failure or timeout there cannot leave the
	// map showing what Odoo no longer has.
	if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
		ProductID:          productID,
		ConnectionID:       connectionID,
		VehicleFitmentID:   existingMap.VehicleFitmentID,
		ListingTitle:       title,
		ExternalID:         externalIDStr,
		ExternalCategoryID: externalCategoryID,
		Status:             odooSyncedStatus,
		ActorID:            systemOdooSyncActorID,
	}); err != nil {
		return fmt.Errorf("error recording channel product map for product %d: %w", productID, err)
	}

	// name is a translatable field: the write above only reached the API
	// user's language, so push the title to every active language too.
	languages, err := productsHandler.ActiveLanguageCodes(ctx, credentials)
	if err != nil {
		log.Printf("odoo update: product %d (odoo template %d) — could not list active languages, title only written in the API user's language: %v", productID, externalID, err)
	} else if err := productsHandler.UpdateProductNameInLanguages(ctx, credentials, externalID, title, languages); err != nil {
		return fmt.Errorf("error updating title of odoo product %d (local product %d): %w", externalID, productID, err)
	}

	if coverImageBase64 != "" {
		if err := imagesHandler.UpdateProductCover(ctx, credentials, externalID, coverImageBase64); err != nil {
			return fmt.Errorf("error updating cover image of odoo product %d (local product %d): %w", externalID, productID, err)
		}
	}

	if err := s.syncProductExtras(ctx, productInfoHandler, fitmentsHandler, credentials, connectionID, product, externalID); err != nil {
		return err
	}

	// The extra photos go last: replacing them is the slowest Odoo call
	// (unlink can take minutes), and a failure or timeout here must not leave
	// the rest of the push — fields, map row, attributes, compatibilities —
	// unapplied.
	if coverImage != nil {
		// Clear out every product.image row already attached to this template
		// before recreating them from ecom_product_images' current state — the
		// simplest way to keep a repeated resync idempotent (no duplicate
		// photos accumulating across runs) without diffing old vs new.
		existingImageIDs, err := imagesHandler.SearchProductImageIDs(ctx, credentials, externalID)
		if err != nil {
			return fmt.Errorf("error listing existing odoo images for product %d (odoo template %d): %w", productID, externalID, err)
		}
		if err := imagesHandler.DeleteProductImages(ctx, credentials, externalID, existingImageIDs); err != nil {
			return fmt.Errorf("error deleting existing odoo images for product %d (odoo template %d): %w", productID, externalID, err)
		}
		for i, image := range extraImages {
			imageBase64, err := s.downloadImageAsBase64(ctx, image.FileID)
			if err != nil {
				return fmt.Errorf("error downloading image %d for product %d: %w", image.ID, productID, err)
			}
			if err := imagesHandler.CreateProductImage(ctx, odooInfra.CreateProductImageRequest{
				Credentials: credentials,
				Vals: odooInfra.CreateProductImageVals{
					ProductTemplateID: externalID,
					Image1920:         imageBase64,
					Name:              fmt.Sprintf("%s_%d", product.SKU, i+1),
				},
			}); err != nil {
				return fmt.Errorf("error uploading image %d for odoo product %d: %w", image.ID, externalID, err)
			}
		}

		// Los videos de YouTube van siempre al final, después de todas las fotos.
		if err := s.createOdooVideos(ctx, imagesHandler, credentials, externalID, product.SKU, productID); err != nil {
			return err
		}
	}

	return nil
}

// syncProductExtras pushes what lives outside product.template's own columns:
// the custom attributes (website.sale.product.info) and the compatibilities.
// Shared by the full update and by the zero-stock-paused resync, which skips
// the rest of update. Unlike create this never aborts on a missing required
// attribute — the listing already exists; a cleared value just drops its row.
func (s *OdooProductSyncService) syncProductExtras(
	ctx context.Context,
	productInfoHandler *odooInfra.ProductInfoHandler,
	fitmentsHandler *odooInfra.FitmentsHandler,
	credentials odooInfra.Credentials,
	connectionID int64,
	product *mysqlInfra.ProductDTO,
	externalID int64,
) error {
	productID := product.ID

	infoEntries, managedInfoKeys, missingRequired, _, err := s.resolveProductInfoEntries(ctx, product, connectionID)
	if err != nil {
		return fmt.Errorf("error resolving odoo custom attributes for product %d: %w", productID, err)
	}
	if len(missingRequired) > 0 {
		log.Printf("odoo update: product %d (odoo template %d) — missing required attributes not sent: %s", productID, externalID, strings.Join(missingRequired, ", "))
	}
	log.Printf("odoo update: product %d (odoo template %d) — sending %d custom attribute(s)", productID, externalID, len(infoEntries))
	if err := s.syncProductInfo(ctx, productInfoHandler, credentials, externalID, infoEntries, managedInfoKeys); err != nil {
		return fmt.Errorf("error syncing odoo product info for product %d (odoo template %d): %w", productID, externalID, err)
	}

	return s.syncProductFitments(ctx, fitmentsHandler, credentials, externalID, productID)
}

// resolveOdooRefreshTitle picks the title to (re-)send to Odoo on a refresh or
// resync. A general listing (no vehicle fitment) always uses the product's
// current ecom_products.name — the same source channel_listings used to build
// it — so renaming the product is picked up; the stored listing_title is only
// a record of what was last sent, and trusting it kept resending the old name.
// A per-vehicle-fitment listing keeps its recorded fitment-specific title
// (product name + vehicle brand/model/years), falling back to the product's
// name when none was recorded. Either way the result goes through
// normalizeOdooTitle, which is idempotent.
func resolveOdooRefreshTitle(existingMap *mysqlInfra.ChannelProductMapDTO, product *mysqlInfra.ProductDTO) string {
	raw := product.Name
	if existingMap.VehicleFitmentID != nil {
		if stored := derefString(existingMap.ListingTitle); strings.TrimSpace(stored) != "" {
			raw = stored
		}
	}
	return normalizeOdooTitle(raw, product.PartNumber)
}

// create builds the full product.template payload and creates it in Odoo,
// requiring a cover image first (a missing one leaves the queue entry
// pending via workers.ErrSyncNotReady instead of failing it), then uploads
// every remaining image. title is used for the listing's
// Name/DescriptionEcommerce instead of product.Name so the same product can
// be listed more than once under a different title (e.g. one per vehicle
// compatibility via Publish); vehicleFitmentID is recorded alongside it in
// ecom_channel_product_map. Images are loaded from imageSourceProductID
// rather than product.ID: normally the same product, but channel_listings
// can point this at a different product in product's succession chain
// (ecom_part_number_supersessions) when product itself has no cover image of
// its own.
//
// Custom attributes: the ODOO channel's ecom_channel_attributes are resolved
// against the product's values (resolveProductInfoEntries) and, once the
// product.template exists, written into Odoo's website.sale.product.info
// key/value model (syncProductInfo). A required attribute with no value aborts
// the whole publish before the product.template is created — same criterion as
// MercadoLibre's createNewItem. See ADR 0004.
func (s *OdooProductSyncService) create(
	ctx context.Context,
	productsHandler *odooInfra.ProductsHandler,
	imagesHandler *odooInfra.ImagesHandler,
	categoriesHandler *odooInfra.CategoriesHandler,
	productInfoHandler *odooInfra.ProductInfoHandler,
	fitmentsHandler *odooInfra.FitmentsHandler,
	credentials odooInfra.Credentials,
	product *mysqlInfra.ProductDTO,
	connectionID int64,
	title string,
	vehicleFitmentID *int64,
	listPrice, qtyAvailable float64,
	imageSourceProductID int64,
) (string, []string, []string, error) {
	title = normalizeOdooTitle(title, product.PartNumber)

	infoEntries, managedInfoKeys, missingRequired, missingOptional, err := s.resolveProductInfoEntries(ctx, product, connectionID)
	if err != nil {
		return "", nil, nil, fmt.Errorf("error resolving odoo custom attributes for product %d: %w", product.ID, err)
	}
	if len(missingRequired) > 0 {
		return "", missingRequired, missingOptional,
			fmt.Errorf("%w for product %d: %s", ErrMissingRequiredOdooAttributes, product.ID, strings.Join(missingRequired, ", "))
	}

	images, err := s.productImagesRepository.FindAllByProductID(ctx, imageSourceProductID)
	if err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error loading images for product %d: %w", imageSourceProductID, err)
	}

	coverImage, extraImages := splitOdooImages(images)

	if coverImage == nil {
		return "", missingRequired, missingOptional, fmt.Errorf("%w: product %d has no cover image (is_first) (image source product %d)", workers.ErrSyncNotReady, product.ID, imageSourceProductID)
	}

	coverImageBase64, err := s.downloadImageAsBase64(ctx, coverImage.FileID)
	if err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error downloading cover image for product %d: %w", product.ID, err)
	}

	categoryID, err := s.resolveConnectionCategoryID(ctx, product, connectionID)
	if err != nil {
		return "", missingRequired, missingOptional, err
	}
	if categoryID == nil {
		return "", missingRequired, missingOptional, fmt.Errorf("%w: product %d has no category", workers.ErrSyncNotReady, product.ID)
	}

	externalCategoryID, err := s.resolveOdooCategory(ctx, categoriesHandler, credentials, *categoryID, connectionID)
	if err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error resolving odoo category for product %d: %w", product.ID, err)
	}

	weight, volume := s.resolveDimensions(ctx, product.ID)

	// DescriptionEcommerce is only populated from ecom_products.description
	// when one exists — an empty ecom_products.description leaves the field
	// unset rather than falling back to title.
	var descriptionEcommerce string
	if product.Description != nil && strings.TrimSpace(*product.Description) != "" {
		descriptionEcommerce = odooDescriptionHTML(*product.Description)
	}

	// Seed sale_ok / status based on the sync_zero_stock_as_paused flow. A
	// brand-new product.template with 0 stock, when the connection opted in,
	// is born published but not buyable (sale_ok=false) and recorded locally
	// as paused/zero_stock so Refresh will reactivate it the moment stock
	// comes back. "connection" is loaded here (not received as a parameter)
	// so Publish's signature stays shared with every other channel. coverImage
	// above already enforced the "has cover image" gate the toggle requires.
	connection, err := s.channelConnectionRepository.FindByID(ctx, connectionID)
	if err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}
	shouldPause := connection != nil && connection.SyncZeroStockAsPaused && qtyAvailable <= 0
	initialSaleOK := true
	initialMapStatus := odooSyncedStatus
	initialPausedReason := ""
	if shouldPause {
		initialSaleOK = false
		initialMapStatus = odooPausedStatus
		initialPausedReason = pausedReasonZeroStock
	}

	vals := odooInfra.CreateProductVals{
		Name:                 title,
		Type:                 odooProductType,
		ListPrice:            listPrice,
		SaleOK:               initialSaleOK,
		IsPublished:          true,
		PurchaseOK:           true,
		Image1920:            coverImageBase64,
		DefaultCode:          product.PartNumber,
		VgSKU:                strings.TrimSpace(product.SKU),
		VgShortDescription:   odooShortDescription(product),
		ShowAvailability:     true,
		IsStorable:           true,
		AllowOutOfStockOrder: false,
		PublicCategIDs:       odooInfra.X2ManyReplace(externalCategoryID),
		DescriptionEcommerce: descriptionEcommerce,
		TaxesID:              odooInfra.X2ManyReplace(odooTaxID),
		QtyAvailable:         qtyAvailable,
		Weight:               weight,
		Volume:               volume,
	}

	externalID, err := productsHandler.CreateProduct(ctx, odooInfra.CreateProductRequest{Credentials: credentials, Vals: vals})
	if err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error creating odoo product for %d: %w", product.ID, err)
	}
	externalIDStr := strconv.FormatInt(externalID, 10)

	if _, err := s.channelProductMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelProductMapInput{
		ProductID:        product.ID,
		ConnectionID:     connectionID,
		VehicleFitmentID: vehicleFitmentID,
		ListingTitle:     title,
		ExternalID:       externalIDStr,
		Status:           initialMapStatus,
		PausedReason:     initialPausedReason,
		ActorID:          systemOdooSyncActorID,
	}); err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error recording channel product map for product %d: %w", product.ID, err)
	}

	// website.sale.product.info is synced after the map row is recorded (like the
	// extra-images loop below): a failure here is reported so the queue row is
	// marked failed, but the listing itself already exists — the next full Sync
	// (update) re-syncs the key/value rows.
	if err := s.syncProductInfo(ctx, productInfoHandler, credentials, externalID, infoEntries, managedInfoKeys); err != nil {
		return "", missingRequired, missingOptional, fmt.Errorf("error syncing odoo product info for product %d (odoo template %d): %w", product.ID, externalID, err)
	}

	// Same failure semantics as website.sale.product.info above: the listing
	// already exists, the next full Sync (update) retries the fitments.
	if err := s.syncProductFitments(ctx, fitmentsHandler, credentials, externalID, product.ID); err != nil {
		return "", missingRequired, missingOptional, err
	}

	for i, image := range extraImages {
		imageBase64, err := s.downloadImageAsBase64(ctx, image.FileID)
		if err != nil {
			return "", missingRequired, missingOptional, fmt.Errorf("error downloading image %d for product %d: %w", image.ID, product.ID, err)
		}

		if err := imagesHandler.CreateProductImage(ctx, odooInfra.CreateProductImageRequest{
			Credentials: credentials,
			Vals: odooInfra.CreateProductImageVals{
				ProductTemplateID: externalID,
				Image1920:         imageBase64,
				Name:              fmt.Sprintf("%s_%d", product.SKU, i+1),
			},
		}); err != nil {
			return "", missingRequired, missingOptional, fmt.Errorf("error uploading image %d for odoo product %d: %w", image.ID, externalID, err)
		}
	}

	// Los videos de YouTube van siempre al final, después de todas las fotos.
	if err := s.createOdooVideos(ctx, imagesHandler, credentials, externalID, product.SKU, imageSourceProductID); err != nil {
		return "", missingRequired, missingOptional, err
	}

	return externalIDStr, missingRequired, missingOptional, nil
}

// odooResyncSkip is what Resync returns, instead of a plain (false, nil), when it
// leaves a product alone on purpose and wants the reason shown to the user.
// channel_listings recognizes it through ResyncSkipReason (duck-typed: that
// package does not import this one) and reports the listing as skipped with the
// reason as its message, not as an error.
type odooResyncSkip struct{ reason string }

func (e *odooResyncSkip) Error() string            { return e.reason }
func (e *odooResyncSkip) ResyncSkipReason() string { return e.reason }

// odooYouTubeMimeType es el mime_type con el que la actualización masiva guarda
// los enlaces de YouTube en ecom_files (ADR 0008).
const odooYouTubeMimeType = "video/youtube"

// splitOdooImages separa las filas de ecom_product_images en portada (is_first)
// y fotos extra.
func splitOdooImages(images []mysqlInfra.ProductImageDTO) (*mysqlInfra.ProductImageDTO, []mysqlInfra.ProductImageDTO) {
	var cover *mysqlInfra.ProductImageDTO
	extra := make([]mysqlInfra.ProductImageDTO, 0, len(images))
	for i := range images {
		if images[i].IsFirst && cover == nil {
			cover = &images[i]
			continue
		}
		extra = append(extra, images[i])
	}
	return cover, extra
}

// createOdooVideos crea un product.image con video_url (sin image_1920) por
// cada video de YouTube del producto (ecom_product_videos; ADR 0008). Los
// videos que son un archivo (mp4, etc.) no se envían: Odoo solo acepta enlaces
// de video por video_url. Se llama siempre después de las fotos, así que los
// videos quedan al final del multimedia.
func (s *OdooProductSyncService) createOdooVideos(
	ctx context.Context,
	imagesHandler *odooInfra.ImagesHandler,
	credentials odooInfra.Credentials,
	externalID int64,
	sku string,
	videoSourceProductID int64,
) error {
	videos, err := s.productVideosRepository.FindAllByProductID(ctx, videoSourceProductID)
	if err != nil {
		return fmt.Errorf("error loading videos for product %d: %w", videoSourceProductID, err)
	}

	n := 0
	for _, video := range videos {
		file, err := s.filesRepository.FindByID(ctx, video.FileID)
		if err != nil {
			return fmt.Errorf("error loading file %d of video %d: %w", video.FileID, video.ID, err)
		}
		if file.MimeType != odooYouTubeMimeType {
			continue
		}

		n++
		if err := imagesHandler.CreateProductImage(ctx, odooInfra.CreateProductImageRequest{
			Credentials: credentials,
			Vals: odooInfra.CreateProductImageVals{
				ProductTemplateID: externalID,
				VideoURL:          file.Path,
				Name:              fmt.Sprintf("%s_video_%d", sku, n),
			},
		}); err != nil {
			return fmt.Errorf("error uploading video %q for odoo product %d: %w", file.Path, externalID, err)
		}
	}
	return nil
}

// odooShortDescriptionMaxRunes is the size of website_vegusa's
// vg_short_description Char field (ampliado a 255 en Odoo, igual que el
// máximo de la descripción corta local).
const odooShortDescriptionMaxRunes = 255

// odooShortDescription returns the product's short description trimmed and cut
// to what vg_short_description accepts (the Excel/UI allow up to 255).
func odooShortDescription(product *mysqlInfra.ProductDTO) string {
	if product.ShortDescription == nil {
		return ""
	}
	runes := []rune(strings.TrimSpace(*product.ShortDescription))
	if len(runes) > odooShortDescriptionMaxRunes {
		runes = runes[:odooShortDescriptionMaxRunes]
	}
	return string(runes)
}

// normalizeOdooTitle applies Odoo's own naming convention to a listing
// title: each word capitalized (rest of the word lowercased, so an
// all-caps ERP name like "FILTRO DE CABINA NISSAN" becomes "Filtro De
// Cabina Nissan" rather than staying shouty), followed by the product's own
// part number in upper case — e.g. "Filtro De Cabina Nissan SAR1234". The part
// number is only appended when the title does not already contain it (as a
// whole token, case-insensitive); when it does, it is kept where it is, in
// upper case. This only affects what's sent to Odoo; other channels
// (MercadoLibre) keep whatever title channel_listings.Service built.
// Idempotent: re-normalizing an already-normalized title (e.g. the stored
// ecom_channel_product_map.listing_title during a refresh) finds the part
// number already there and never appends a second copy.
func normalizeOdooTitle(title, partNumber string) string {
	partNumber = strings.ToUpper(strings.TrimSpace(partNumber))

	words := strings.Fields(strings.TrimSpace(title))
	for i, word := range words {
		runes := []rune(strings.ToLower(word))
		runes[0] = unicode.ToUpper(runes[0])
		words[i] = string(runes)
	}
	capitalized := strings.Join(words, " ")

	if partNumber == "" {
		return capitalized
	}

	if start := indexOfToken(capitalized, partNumber); start >= 0 {
		// Keep the first occurrence and drop any repeats (a title stored by an
		// earlier version could carry the part number twice).
		head := capitalized[:start] + partNumber
		tail := capitalized[start+len(partNumber):]
		for {
			i := indexOfToken(tail, partNumber)
			if i < 0 {
				break
			}
			tail = tail[:i] + tail[i+len(partNumber):]
		}
		return strings.Join(strings.Fields(head+tail), " ")
	}

	return strings.TrimSpace(capitalized + " " + partNumber)
}

// indexOfToken returns the byte offset of the first case-insensitive
// occurrence of token in text that is not glued to other letters or digits
// (so part number "123" is not found inside "1234"), or -1. Only ASCII-safe
// matches are reported: if upper-casing changes byte lengths, it gives up.
func indexOfToken(text, token string) int {
	upper := strings.ToUpper(text)
	if len(upper) != len(text) || token == "" {
		return -1
	}

	for from := 0; from <= len(upper)-len(token); {
		i := strings.Index(upper[from:], token)
		if i < 0 {
			return -1
		}
		start := from + i
		end := start + len(token)

		before, _ := utf8.DecodeLastRuneInString(upper[:start])
		after, _ := utf8.DecodeRuneInString(upper[end:])
		boundaryBefore := start == 0 || !(unicode.IsLetter(before) || unicode.IsDigit(before))
		boundaryAfter := end == len(upper) || !(unicode.IsLetter(after) || unicode.IsDigit(after))
		if boundaryBefore && boundaryAfter {
			return start
		}
		from = start + 1
	}
	return -1
}

// priceOrStockChangedSince reports whether a product's effective price or
// any of its stock rows changed after sinceUTC — comparing against
// ecom_product_prices.updated_at (MySQL-managed, stamped on every write) and
// ecom_product_stock.last_sync_at (stamped only when a sync actually wrote a
// different available_qty — see sync_nissan.go's syncProductStock/
// syncNissanPrice), the same timestamps already used to skip redundant
// writes there. Shared by both MercadoLibre's and Odoo's Refresh so a
// channel refresh only ever calls out to a marketplace for a listing whose
// price or stock could plausibly have moved. A nil sinceUTC (the listing has
// no last_synced_at yet) always reports changed, since there is nothing to
// compare against.
func priceOrStockChangedSince(priceUpdatedAt time.Time, stocks []mysqlInfra.ProductStockDTO, sinceUTC *time.Time) bool {
	if sinceUTC == nil {
		return true
	}
	if priceUpdatedAt.After(*sinceUTC) {
		return true
	}
	for _, stock := range stocks {
		if stock.LastSyncAt != nil && stock.LastSyncAt.After(*sinceUTC) {
			return true
		}
	}
	return false
}

type odooOmitCategoryKey struct{}

// withOdooOmitCategory makes update leave the category out of the write (Odoo
// keeps whatever it has) and keep the map row's external_category_id as is.
func withOdooOmitCategory(ctx context.Context) context.Context {
	return context.WithValue(ctx, odooOmitCategoryKey{}, true)
}

func odooOmitCategory(ctx context.Context) bool {
	v, _ := ctx.Value(odooOmitCategoryKey{}).(bool)
	return v
}

// resolveConnectionCategoryID returns the local ecom_categories id to
// resolve product's Odoo category from on connectionID: a per-connection
// selection picked in the "Sincronización" tab before this product had any
// listing there (ecom_channel_product_category_selection — see ADR 0005)
// takes priority when present; otherwise product's own catalog category is
// used as before (nil if it has none), preserving prior behavior for
// connections that never went through the picker.
func (s *OdooProductSyncService) resolveConnectionCategoryID(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64) (*int64, error) {
	selection, err := s.categorySelectionRepository.FindByProductAndConnection(ctx, product.ID, connectionID)
	if err != nil && !errors.Is(err, mysqlInfra.ErrChannelProductCategorySelectionNotFound) {
		return nil, fmt.Errorf("error loading category selection for product %d: %w", product.ID, err)
	}
	if selection != nil {
		categoryID := selection.CategoryID
		return &categoryID, nil
	}
	return product.CategoryID, nil
}

// resolveOdooCategory returns the Odoo product.public.category id that maps
// to categoryID on connectionID, creating it (and, recursively, whatever
// ancestor up to the root is also missing) in Odoo first if no
// ecom_channel_category_map row exists for it yet. Unlike MercadoLibre's
// EnsureLocalCategory (external category -> local hierarchy), this resolves
// the opposite direction: ecom_categories already has the full hierarchy
// (category_id is assigned directly on ecom_products), so it's replicated
// upward into Odoo instead of downloaded from it.
func (s *OdooProductSyncService) resolveOdooCategory(
	ctx context.Context,
	categoriesHandler *odooInfra.CategoriesHandler,
	credentials odooInfra.Credentials,
	categoryID, connectionID int64,
) (int64, error) {
	existing, err := s.channelCategoryMapRepository.FindByCategoryAndConnection(ctx, categoryID, connectionID)
	if err != nil && !errors.Is(err, mysqlInfra.ErrChannelCategoryMapNotFound) {
		return 0, fmt.Errorf("error loading channel category map for category %d: %w", categoryID, err)
	}
	if existing != nil {
		externalID, err := strconv.ParseInt(strings.TrimSpace(existing.ExternalCategoryID), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("error parsing external category id %q: %w", existing.ExternalCategoryID, err)
		}
		return externalID, nil
	}

	category, err := s.categoriesRepository.FindByID(ctx, categoryID)
	if err != nil {
		return 0, fmt.Errorf("error loading category %d: %w", categoryID, err)
	}

	var parentExternalID *int64
	if category.ParentID != nil {
		resolvedParentID, err := s.resolveOdooCategory(ctx, categoriesHandler, credentials, *category.ParentID, connectionID)
		if err != nil {
			return 0, err
		}
		parentExternalID = &resolvedParentID
	}

	externalID, err := categoriesHandler.CreateCategory(ctx, odooInfra.CreateCategoryRequest{
		Credentials: credentials,
		Vals: odooInfra.CreateCategoryVals{
			Name:     category.Name,
			ParentID: parentExternalID,
		},
	})
	if err != nil {
		return 0, fmt.Errorf("error creating odoo category %q: %w", category.Name, err)
	}

	name := category.Name
	if _, err := s.channelCategoryMapRepository.Upsert(ctx, mysqlInfra.UpsertChannelCategoryMapInput{
		CategoryID:           categoryID,
		ConnectionID:         connectionID,
		ExternalCategoryID:   strconv.FormatInt(externalID, 10),
		ExternalCategoryName: &name,
		ActorID:              systemOdooSyncActorID,
	}); err != nil {
		return 0, fmt.Errorf("error recording channel category map for category %d: %w", categoryID, err)
	}

	return externalID, nil
}

// odooProductInfoEntry is one resolved website.sale.product.info key/value pair
// ready to push to Odoo.
type odooProductInfoEntry struct {
	Key   string
	Value string
}

// resolveProductInfoEntries reads every custom attribute the ODOO channel
// exposes (ecom_channel_attributes — channel-wide category_id NULL slots, plus
// any scoped to product's own category — see ADR 0004) and builds the
// website.sale.product.info rows to push:
//
//   - source_type 'custom_attribute' → the product's own ecom_product_attributes
//     value, rendered as text; a slot the product has no value for is simply
//     skipped (the slots are channel-wide, so this is expected), unless it's
//     explicitly is_required, which goes to missingRequired and aborts.
//   - source_type 'static_value'     → the fixed value, same for every product.
//   - source_type 'system_field'     → skipped: that data already reaches Odoo
//     through product.template fields (default_code, name, category, dimensions),
//     matching resolveCustomAttributes on the MercadoLibre side.
//
// managedKeys is the set of external_key values across every applicable slot —
// syncProductInfo only ever deletes rows whose key is in this set, so keys added
// by hand in Odoo survive.
func (s *OdooProductSyncService) resolveProductInfoEntries(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64) (entries []odooProductInfoEntry, managedKeys map[string]bool, missingRequired, missingOptional []string, err error) {
	channel, err := s.channelRepository.FindByCode(ctx, odooChannelCode)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("error loading %s channel: %w", odooChannelCode, err)
	}

	slots, err := s.channelAttributesRepository.FindApplicable(ctx, channel.ID, product.CategoryID)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("error loading %s channel attributes: %w", odooChannelCode, err)
	}

	productAttrs, err := s.productAttributesRepository.FindByProductID(ctx, product.ID)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("error loading attributes for product %d: %w", product.ID, err)
	}
	valueByAttr := make(map[int64]mysqlInfra.ProductAttributeDTO, len(productAttrs))
	for _, pa := range productAttrs {
		valueByAttr[pa.AttributeID] = pa
	}

	managedKeys = make(map[string]bool)
	entries = make([]odooProductInfoEntry, 0, len(slots))
	seenKey := make(map[string]bool)

	for _, slot := range slots {
		if slot.ExternalKey == nil {
			continue
		}
		key := strings.TrimSpace(*slot.ExternalKey)
		if key == "" || seenKey[key] {
			// FindApplicable returns category-specific rows before channel-wide
			// ones; the first slot seen for a key wins, mirroring the checklist.
			continue
		}
		seenKey[key] = true
		managedKeys[key] = true

		m, mapErr := s.channelAttributeMapRepository.FindByChannelAttributeAndConnection(ctx, slot.ID, connectionID)
		if mapErr != nil {
			if errors.Is(mapErr, mysqlInfra.ErrChannelAttributeMapNotFound) {
				continue
			}
			return nil, nil, nil, nil, fmt.Errorf("error resolving channel attribute map for slot %d: %w", slot.ID, mapErr)
		}

		switch m.SourceType {
		case "static_value":
			if m.StaticValue != nil && strings.TrimSpace(*m.StaticValue) != "" {
				entries = append(entries, odooProductInfoEntry{Key: key, Value: strings.TrimSpace(*m.StaticValue)})
			}
		case "custom_attribute":
			if m.AttributeID == nil {
				continue
			}
			rendered := ""
			if value, ok := valueByAttr[*m.AttributeID]; ok {
				r, renderErr := s.renderProductAttributeValue(ctx, value)
				if renderErr != nil {
					return nil, nil, nil, nil, fmt.Errorf("error rendering attribute %d for product %d: %w", *m.AttributeID, product.ID, renderErr)
				}
				rendered = r
			}
			if strings.TrimSpace(rendered) == "" {
				// The slots are channel-wide, not per product (ADR 0004): a
				// product simply not having a value for one is the norm, not a
				// gap to report. Only a slot explicitly flagged is_required (rare;
				// SetValue never sets it) blocks the publish.
				if slot.IsRequired {
					missingRequired = append(missingRequired, key)
				}
				continue
			}
			entries = append(entries, odooProductInfoEntry{Key: key, Value: rendered})
		default:
			// system_field (and anything else): not pushed to website.sale.product.info.
			continue
		}
	}

	return entries, managedKeys, missingRequired, missingOptional, nil
}

// renderProductAttributeValue renders whichever typed column an
// ecom_product_attributes row has set as the plain text Odoo's
// website.sale.product.info.info_value (a Char) expects — mirrors
// product_attributes_checklist.renderAttributeValue. An enum option is sent by
// its display value: Odoo's key/value model has no closed lists or value ids.
func (s *OdooProductSyncService) renderProductAttributeValue(ctx context.Context, pa mysqlInfra.ProductAttributeDTO) (string, error) {
	switch {
	case pa.OptionID != nil:
		option, err := s.attributeOptionsRepository.FindByID(ctx, *pa.OptionID)
		if err != nil {
			if errors.Is(err, mysqlInfra.ErrAttributeOptionNotFound) {
				return "", nil
			}
			return "", err
		}
		return strings.TrimSpace(option.Value), nil
	case pa.ValueText != nil:
		return strings.TrimSpace(*pa.ValueText), nil
	case pa.ValueNumber != nil:
		return strconv.FormatFloat(*pa.ValueNumber, 'f', -1, 64), nil
	case pa.ValueBool != nil:
		if *pa.ValueBool {
			return "Sí", nil
		}
		return "No", nil
	case pa.ValueDate != nil:
		return pa.ValueDate.Format(time.DateOnly), nil
	}
	return "", nil
}

// resolveProductFitments builds the complete list of machine/vehicle
// compatibilities of productID as Odoo's machine.model rows: one per distinct
// vehicle fitment (years included; motor/position/side stay out) and one per
// equipment fitment. See ADR 0006.
func (s *OdooProductSyncService) resolveProductFitments(ctx context.Context, productID int64) ([]odooInfra.Fitment, error) {
	vehicleFitments, err := s.fitmentsRepository.FindVehicleFitmentsByProductID(ctx, productID)
	if err != nil {
		return nil, err
	}
	equipmentFitments, err := s.fitmentsRepository.FindEquipmentFitmentsByProductID(ctx, productID)
	if err != nil {
		return nil, err
	}

	fitments := make([]odooInfra.Fitment, 0, len(vehicleFitments)+len(equipmentFitments))

	for _, vehicle := range vehicleFitments {
		// One machine.model per individual year, with year_start == year_end, so
		// Odoo names it "Versa Nissan 2016" instead of "2016+" (year_end 0 means
		// open-ended there) or "2016-2018". A single-year fitment keeps the plain
		// ref; a range gets a per-year suffix so each model has its own ecom_ref.
		years := yearsInRange(vehicle.YearStart, vehicle.YearEnd)
		for _, year := range years {
			ref := odooVehicleFitmentRefPrefix + strconv.FormatInt(vehicle.FitmentID, 10)
			if len(years) > 1 {
				ref += ":" + strconv.Itoa(year)
			}
			fitments = append(fitments, odooInfra.Fitment{
				EcomRef:   ref,
				Name:      vehicle.Model,
				YearStart: year,
				YearEnd:   year,
				Brand: odooInfra.FitmentBrand{
					EcomRef: odooBrandRefPrefix + strconv.FormatInt(vehicle.BrandID, 10),
					Name:    vehicle.BrandName,
				},
				Type: odooInfra.FitmentType{Name: odooVehicleMachineTypeName, IsVehicle: true},
			})
		}
	}

	for _, equipment := range equipmentFitments {
		fitments = append(fitments, odooInfra.Fitment{
			EcomRef: odooEquipmentFitmentRefPrefix + strconv.FormatInt(equipment.FitmentID, 10),
			// ecom_equipment_fitment requires a model or a serie (or both); Odoo has
			// a single name column.
			Name: strings.TrimSpace(equipment.Model + " " + equipment.Serie),
			Brand: odooInfra.FitmentBrand{
				EcomRef: odooBrandRefPrefix + strconv.FormatInt(equipment.BrandID, 10),
				Name:    equipment.BrandName,
			},
			Type: odooInfra.FitmentType{
				EcomRef: odooEquipmentTypeRefPrefix + strconv.FormatInt(equipment.EquipmentTypeID, 10),
				Name:    equipment.EquipmentTypeName,
			},
		})
	}

	return fitments, nil
}

// syncProductFitments pushes productID's compatibilities to Odoo's
// website_vegusa module for template productTmplID. It always
// sends the complete list, an empty one included, so a compatibility removed
// in core-orchestrator is removed from Odoo too; the module only ever removes
// models it previously received (those with an ecom_ref), never ones loaded by
// hand. Requires the module to be upgraded to 1.1.0 first. See ADR 0006.
func (s *OdooProductSyncService) syncProductFitments(
	ctx context.Context,
	handler *odooInfra.FitmentsHandler,
	credentials odooInfra.Credentials,
	productTmplID int64,
	productID int64,
) error {
	_, err := s.pushProductFitments(ctx, handler, credentials, productTmplID, productID)
	return err
}

// pushProductFitments is syncProductFitments returning Odoo's linked/unlinked
// summary, for callers that report it.
func (s *OdooProductSyncService) pushProductFitments(
	ctx context.Context,
	handler *odooInfra.FitmentsHandler,
	credentials odooInfra.Credentials,
	productTmplID int64,
	productID int64,
) (*odooInfra.SyncFitmentsResult, error) {
	fitments, err := s.resolveProductFitments(ctx, productID)
	if err != nil {
		return nil, fmt.Errorf("error resolving fitments for product %d: %w", productID, err)
	}

	// The product's own brand always goes to Odoo's machine.brand, with or
	// without compatibilities.
	productBrand, err := s.fitmentsRepository.FindProductBrand(ctx, productID)
	if err != nil {
		return nil, err
	}
	var brand *odooInfra.FitmentBrand
	if productBrand != nil {
		brand = &odooInfra.FitmentBrand{
			EcomRef: odooBrandRefPrefix + strconv.FormatInt(productBrand.BrandID, 10),
			Name:    productBrand.BrandName,
		}
	}

	result, err := handler.SyncProductFitments(ctx, credentials, productTmplID, fitments, brand)
	if err != nil {
		return nil, fmt.Errorf("error syncing odoo fitments for product %d (odoo template %d): %w", productID, productTmplID, err)
	}

	if result.Linked > 0 || result.Unlinked > 0 {
		log.Printf("odoo fitments: product %d (odoo template %d) — %d linked, %d unlinked", productID, productTmplID, result.Linked, result.Unlinked)
	}

	return result, nil
}

// SyncCompatibilities pushes only product's machine/vehicle compatibilities to
// its already-published Odoo template (listing.ExternalID), leaving price,
// stock, sale_ok, attributes and images untouched — so it also applies to
// paused listings. It always sends the product's complete list (see
// syncProductFitments). Implements channel_listings.CompatibilitiesSyncer;
// updated is true when Odoo linked or unlinked any model.
func (s *OdooProductSyncService) SyncCompatibilities(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, string, error) {
	externalIDStr := strings.TrimSpace(derefString(listing.ExternalID))
	templateID, err := strconv.ParseInt(externalIDStr, 10, 64)
	if err != nil {
		return false, "", fmt.Errorf("error parsing external id %q for product %d: %w", externalIDStr, product.ID, err)
	}

	values, err := LoadOdooConnectionValues(ctx, s.credentialsRepository, s.settingsRepository, connectionID)
	if err != nil {
		return false, "", fmt.Errorf("error loading odoo connection %d: %w", connectionID, err)
	}

	odooURL, ok := values["odoo_url"]
	if !ok || odooURL == "" {
		return false, "", fmt.Errorf("%w: odoo_url", ErrMissingOdooSettings)
	}
	apiKey, ok := values["apikey"]
	if !ok || apiKey == "" {
		return false, "", fmt.Errorf("%w: ApiKey", ErrMissingOdooCredentials)
	}
	credentials := odooInfra.Credentials{APIKey: apiKey, Database: values["x-odoo-database"]}

	client := odooInfra.NewClient(s.odooAPIClient, odooURL, s.rateLimiter)
	result, err := s.pushProductFitments(ctx, odooInfra.NewFitmentsHandler(client), credentials, templateID, product.ID)
	if err != nil {
		return false, "", err
	}

	message := fmt.Sprintf("compatibilidades sincronizadas: %d vinculadas, %d desvinculadas", result.Linked, result.Unlinked)
	if len(result.Skipped) > 0 {
		message += fmt.Sprintf("; %d omitidas por chocar con un modelo existente en Odoo (%s)", len(result.Skipped), strings.Join(result.Skipped, ", "))
	}
	return result.Linked > 0 || result.Unlinked > 0, message, nil
}

// syncProductInfo reconciles Odoo's website.sale.product.info rows for
// productTmplID against entries: values that changed are written, missing keys
// are created, and rows whose key is in managedKeys but no longer in entries (a
// cleared attribute value) are deleted. Rows with keys outside managedKeys —
// added by hand in Odoo — are never touched. The unique (product_tmpl_id,
// info_key) in the Odoo plugin makes the create/write split safe. See ADR 0004.
func (s *OdooProductSyncService) syncProductInfo(
	ctx context.Context,
	handler *odooInfra.ProductInfoHandler,
	credentials odooInfra.Credentials,
	productTmplID int64,
	entries []odooProductInfoEntry,
	managedKeys map[string]bool,
) error {
	current, err := handler.SearchReadByProductTemplate(ctx, credentials, productTmplID)
	if err != nil {
		return fmt.Errorf("error loading website.sale.product.info for template %d: %w", productTmplID, err)
	}

	currentByKey := make(map[string]odooInfra.ProductInfoRecord, len(current))
	for _, row := range current {
		currentByKey[string(row.InfoKey)] = row
	}

	desiredKeys := make(map[string]bool, len(entries))
	toCreate := make([]odooInfra.CreateProductInfoVals, 0)

	for i, entry := range entries {
		desiredKeys[entry.Key] = true
		sequence := (i + 1) * odooProductInfoSequenceStep

		existing, ok := currentByKey[entry.Key]
		if !ok {
			toCreate = append(toCreate, odooInfra.CreateProductInfoVals{
				ProductTmplID: productTmplID,
				InfoKey:       entry.Key,
				InfoValue:     entry.Value,
				Sequence:      sequence,
			})
			continue
		}
		if string(existing.InfoValue) != entry.Value {
			if err := handler.WriteProductInfo(ctx, credentials, existing.ID, odooInfra.UpdateProductInfoVals{InfoValue: entry.Value}); err != nil {
				return fmt.Errorf("error updating website.sale.product.info %q for template %d: %w", entry.Key, productTmplID, err)
			}
		}
	}

	if _, err := handler.CreateProductInfo(ctx, credentials, toCreate); err != nil {
		return fmt.Errorf("error creating website.sale.product.info rows for template %d: %w", productTmplID, err)
	}

	staleIDs := make([]int64, 0)
	for _, row := range current {
		key := string(row.InfoKey)
		if managedKeys[key] && !desiredKeys[key] {
			staleIDs = append(staleIDs, row.ID)
		}
	}
	if err := handler.UnlinkProductInfo(ctx, credentials, staleIDs); err != nil {
		return fmt.Errorf("error deleting stale website.sale.product.info rows for template %d: %w", productTmplID, err)
	}

	return nil
}

func (s *OdooProductSyncService) sumAvailableStock(ctx context.Context, productID, connectionID int64) (float64, error) {
	stocks, err := s.productStockRepository.FindByProductID(ctx, productID)
	if err != nil {
		return 0, err
	}
	return s.availableStock(ctx, productID, connectionID, stocks)
}

// availableStock es lo que se envía a connectionID: la existencia menos lo
// apartado.
func (s *OdooProductSyncService) availableStock(ctx context.Context, productID, connectionID int64, stocks []mysqlInfra.ProductStockDTO) (float64, error) {
	total := physicalStock(stocks)
	if s.stockAvailability == nil {
		return float64(total), nil
	}
	available, err := s.stockAvailability.Available(ctx, productID, connectionID, total)
	return float64(available), err
}

// SetStockAvailability resta lo apartado por ventas sin entregar (ADR 0014).
// Llamar antes de atender peticiones.
func (s *OdooProductSyncService) SetStockAvailability(availability domain.StockAvailability) {
	s.stockAvailability = availability
}

type forcedStockPushKey struct{}

func forcedStockPush(ctx context.Context) bool {
	forced, _ := ctx.Value(forcedStockPushKey{}).(bool)
	return forced
}

// PushStock implements channel_listings.StockPusher: a Refresh that is not
// skipped for lack of a detected change.
func (s *OdooProductSyncService) PushStock(ctx context.Context, product *mysqlInfra.ProductDTO, connectionID int64, listing *mysqlInfra.ChannelProductMapDTO) (bool, error) {
	return s.Refresh(context.WithValue(ctx, forcedStockPushKey{}, true), product, connectionID, listing)
}

// resolveDimensions returns a product's weight (kg, same unit Odoo and
// ecom_product_dimensions both use — no conversion needed) and volume
// converted from ecom_product_dimensions' cm³ into Odoo's m³, falling back
// to 1/1 when the product has no ecom_product_dimensions row at all, or when
// a stored value fails to parse.
func (s *OdooProductSyncService) resolveDimensions(ctx context.Context, productID int64) (weight, volume float64) {
	dimensions, err := s.productDimensionsRepository.FindByProductID(ctx, productID)
	if err != nil {
		return odooDefaultWeight, odooDefaultVolume
	}

	weight, err = strconv.ParseFloat(strings.TrimSpace(dimensions.Weight), 64)
	if err != nil {
		weight = odooDefaultWeight
	}

	volumeCM3, err := strconv.ParseFloat(strings.TrimSpace(dimensions.Volume), 64)
	if err != nil {
		return weight, odooDefaultVolume
	}

	return weight, volumeCM3 / odooCM3PerM3
}

func (s *OdooProductSyncService) downloadImageAsBase64(ctx context.Context, fileID int64) (string, error) {
	file, err := s.filesRepository.FindByID(ctx, fileID)
	if err != nil {
		return "", fmt.Errorf("error loading file %d: %w", fileID, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.Path, nil)
	if err != nil {
		return "", fmt.Errorf("invalid image url %q: %w", file.Path, err)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("error downloading image %q: %w", file.Path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("unexpected status %d downloading image %q", resp.StatusCode, file.Path)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("error reading image %q: %w", file.Path, err)
	}

	return base64.StdEncoding.EncodeToString(optimizeImageForOdoo(data)), nil
}
