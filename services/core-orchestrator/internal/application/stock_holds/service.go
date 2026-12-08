package stockholds

import (
	"context"
	"math"
	"sort"
	"time"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

type repository interface {
	AppliedStockSyncs(ctx context.Context) (map[string]time.Time, error)
	ListCandidates(ctx context.Context, productID int64, releasedBefore time.Time) ([]mysqlInfra.StockHoldCandidate, error)
}

type Service struct {
	repository repository
	settings   settingsStore
	now        func() time.Time
}

func NewService(repo *mysqlInfra.StockHoldsRepository, settings *mysqlInfra.StockHoldPushRepository) *Service {
	return &Service{repository: repo, settings: settings, now: time.Now}
}

// Line es una línea de venta que aparta stock.
type Line struct {
	SaleID         int64      `json:"saleId"`
	ExternalID     string     `json:"-"`
	ConnectionID   int64      `json:"connectionId"`
	ConnectionName string     `json:"connectionName"`
	ChannelCode    string     `json:"channelCode"`
	ChannelName    string     `json:"channelName"`
	Folio          string     `json:"folio"`
	OrderedAt      time.Time  `json:"orderedAt"`
	OrderStatus    string     `json:"orderStatus"`
	PaymentStatus  string     `json:"paymentStatus"`
	ShippingStatus string     `json:"shippingStatus"`
	ProductID      *int64     `json:"productId"`
	SKU            *string    `json:"sku"`
	Title          *string    `json:"title"`
	Quantity       float64    `json:"quantity"`
	Reason         string     `json:"reason"`
	ReleasesAt     *time.Time `json:"releasesAt"`
}

// Product resume lo apartado de un producto.
type Product struct {
	ProductID int64   `json:"productId"`
	SKU       string  `json:"sku"`
	Name      string  `json:"name"`
	Stock     int64   `json:"stock"`
	Reserved  int64   `json:"reserved"`
	Available int64   `json:"available"`
	Lines     []*Line `json:"lines"`
}

// Report es la vista "Stock apartado". Unlinked son líneas que apartarían stock
// pero no se pudieron vincular a un producto.
type Report struct {
	Products []*Product `json:"products"`
	Unlinked []*Line    `json:"unlinked"`
}

// ProductHolds es lo apartado de un producto.
type ProductHolds struct {
	Reserved int64   `json:"reserved"`
	Lines    []*Line `json:"lines"`
}

func (s *Service) holds(ctx context.Context, productID int64) ([]mysqlInfra.StockHoldCandidate, []*Line, error) {
	applied, err := s.repository.AppliedStockSyncs(ctx)
	if err != nil {
		return nil, nil, err
	}
	candidates, err := s.repository.ListCandidates(ctx, productID, releasedBefore(applied))
	if err != nil {
		return nil, nil, err
	}

	now := s.now()
	kept := make([]mysqlInfra.StockHoldCandidate, 0, len(candidates))
	lines := make([]*Line, 0, len(candidates))
	for _, c := range candidates {
		hold := evaluate(c, applied, now)
		if hold == nil {
			continue
		}
		kept = append(kept, c)
		lines = append(lines, toLine(c, hold))
	}
	return kept, lines, nil
}

// releasedBefore es la fecha antes de la cual cualquier entrega ya quedó
// cubierta, sea cual sea la fuente del producto; cero si falta algún flujo.
func releasedBefore(applied map[string]time.Time) time.Time {
	erp, hasErp := applied[domain.ErpFeedStock]
	nissan, hasNissan := applied[domain.ErpFeedNissanStock]
	if !hasErp || !hasNissan {
		return time.Time{}
	}
	if nissan.Before(erp) {
		return nissan
	}
	return erp
}

func toLine(c mysqlInfra.StockHoldCandidate, hold *Hold) *Line {
	folio := c.ExternalID
	if c.OrderNumber != nil && *c.OrderNumber != "" {
		folio = *c.OrderNumber
	}
	sku, title := c.ProductSKU, c.ProductName
	if c.ProductID == nil {
		sku, title = c.ItemSKU, c.ItemTitle
	}
	return &Line{
		SaleID: c.SaleID, ExternalID: c.ExternalID, ConnectionID: c.ConnectionID, ConnectionName: c.ConnectionName,
		ChannelCode: c.ChannelCode, ChannelName: c.ChannelName, Folio: folio, OrderedAt: c.OrderedAt,
		OrderStatus: c.OrderStatus, PaymentStatus: c.PaymentStatus, ShippingStatus: c.ShippingStatus,
		ProductID: c.ProductID, SKU: sku, Title: title, Quantity: c.Quantity,
		Reason: hold.Reason, ReleasesAt: hold.Until,
	}
}

// wholeUnits redondea hacia arriba: ante la duda se aparta la pieza completa.
func wholeUnits(quantity float64) int64 {
	return int64(math.Ceil(quantity - 1e-9))
}

// ForProduct devuelve lo apartado de un producto.
func (s *Service) ForProduct(ctx context.Context, productID int64) (*ProductHolds, error) {
	_, lines, err := s.holds(ctx, productID)
	if err != nil {
		return nil, err
	}
	total := 0.0
	for _, line := range lines {
		total += line.Quantity
	}
	return &ProductHolds{Reserved: wholeUnits(total), Lines: lines}, nil
}

// Report agrupa por producto todo lo que está apartado.
func (s *Service) Report(ctx context.Context) (*Report, error) {
	candidates, lines, err := s.holds(ctx, 0)
	if err != nil {
		return nil, err
	}

	report := &Report{Products: []*Product{}, Unlinked: []*Line{}}
	byID := map[int64]*Product{}
	totals := map[int64]float64{}
	for i, line := range lines {
		if line.ProductID == nil {
			report.Unlinked = append(report.Unlinked, line)
			continue
		}
		id := *line.ProductID
		product := byID[id]
		if product == nil {
			product = &Product{ProductID: id, Stock: candidates[i].ProductStock}
			if line.SKU != nil {
				product.SKU = *line.SKU
			}
			if line.Title != nil {
				product.Name = *line.Title
			}
			byID[id] = product
			report.Products = append(report.Products, product)
		}
		product.Lines = append(product.Lines, line)
		totals[id] += line.Quantity
	}
	for _, product := range report.Products {
		product.Reserved = wholeUnits(totals[product.ProductID])
		product.Available = max(0, product.Stock-product.Reserved)
	}
	// Primero los que ya no alcanzan para lo vendido.
	sort.SliceStable(report.Products, func(i, j int) bool {
		a, b := report.Products[i], report.Products[j]
		if shortA, shortB := a.Reserved > a.Stock, b.Reserved > b.Stock; shortA != shortB {
			return shortA
		}
		return a.SKU < b.SKU
	})
	return report, nil
}
