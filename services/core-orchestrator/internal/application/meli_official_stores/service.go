// Package meli_official_stores lists the MercadoLibre Official Stores a
// connection's account has access to and moves already-published listings into
// one of them, in batches capped at MaxAssignBatch. MercadoLibre is the source
// of truth; every store read from it is mirrored locally only so the listings
// view can filter by it.
package meli_official_stores

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	mercadoLibreInfra "core-orchestrator/internal/infrastructure/marketplace/mercadolibre"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	// MaxAssignBatch caps how many listings one assignment may carry.
	MaxAssignBatch = 100
	// maxLookupBatch matches the largest page of the listings view.
	maxLookupBatch = 200

	mercadoLibreChannelCode = "MERCADOLIBRE"
	closedStatus            = "closed"
)

// Outcomes of one listing within an assignment.
const (
	OutcomeAssigned  = "assigned"
	OutcomeUnchanged = "unchanged"
	OutcomeSkipped   = "skipped"
	OutcomeError     = "error"
)

var (
	ErrInvalidConnection = errors.New("conexión inválida")
	ErrNotMercadoLibre   = errors.New("la conexión no es de MercadoLibre")
	ErrInvalidListings   = errors.New("lista de publicaciones inválida")
	ErrUnknownStore      = errors.New("la tienda oficial no pertenece a la cuenta de esta conexión")
)

type TokenProvider interface {
	EnsureValidAccessToken(ctx context.Context, connectionID int64) (string, error)
}

type UsersAPI interface {
	GetMe(ctx context.Context, accessToken string) (*mercadoLibreInfra.Me, error)
	GetOfficialStores(ctx context.Context, accessToken string, userID int64) ([]mercadoLibreInfra.OfficialStore, error)
}

type ItemsAPI interface {
	GetItemsOfficialStore(ctx context.Context, accessToken string, externalIDs []string) (map[string]mercadoLibreInfra.ItemOfficialStore, error)
	UpdateItemOfficialStore(ctx context.Context, accessToken, externalID string, officialStoreID int64) error
}

type ConnectionFinder interface {
	FindByID(ctx context.Context, id int64) (*mysqlInfra.ChannelConnectionDTO, error)
}

type ChannelFinder interface {
	FindByID(ctx context.Context, id int64) (*mysqlInfra.ChannelDTO, error)
}

type ListingRepository interface {
	FindByConnectionAndIDs(ctx context.Context, connectionID int64, ids []int64) ([]mysqlInfra.ChannelProductMapDTO, error)
	FindPublicationsForStoreRead(ctx context.Context, connectionID, afterID int64, onlyUnread bool, limit int) ([]mysqlInfra.ChannelProductMapDTO, error)
	OfficialStoreSyncStatus(ctx context.Context, connectionID int64) (mysqlInfra.ListingStoreSyncStatus, error)
	SaveOfficialStores(ctx context.Context, snapshots []mysqlInfra.ListingStoreSnapshot) error
}

type EventRecorder interface {
	Record(ctx context.Context, in mysqlInfra.RecordListingEventInput) error
}

type Store struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// ListingStore is the live Official Store of one listing. Known is false when
// MercadoLibre didn't report the item.
type ListingStore struct {
	ListingID       int64  `json:"listingId"`
	Known           bool   `json:"known"`
	OfficialStoreID *int64 `json:"officialStoreId"`
}

type AssignInput struct {
	ConnectionID    int64
	OfficialStoreID int64
	ListingIDs      []int64
	ActorID         int64
}

type ListingResult struct {
	ListingID  int64  `json:"listingId"`
	ExternalID string `json:"externalId,omitempty"`
	Outcome    string `json:"outcome"`
	Message    string `json:"message,omitempty"`
}

type AssignResult struct {
	Results []ListingResult `json:"results"`
}

type Service struct {
	tokens      TokenProvider
	users       UsersAPI
	items       ItemsAPI
	connections ConnectionFinder
	channels    ChannelFinder
	listings    ListingRepository
	events      EventRecorder
}

func NewService(tokens TokenProvider, users UsersAPI, items ItemsAPI, connections ConnectionFinder, channels ChannelFinder, listings ListingRepository, events EventRecorder) *Service {
	return &Service{tokens: tokens, users: users, items: items, connections: connections, channels: channels, listings: listings, events: events}
}

// Stores returns the Official Stores of the account linked to connectionID.
func (s *Service) Stores(ctx context.Context, connectionID int64) ([]Store, error) {
	token, err := s.accessToken(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return s.stores(ctx, token)
}

// ListingStores reads from MercadoLibre the Official Store of each listing (ids
// of ecom_channel_product_map). Listings of another connection or without an
// external id are left out.
func (s *Service) ListingStores(ctx context.Context, connectionID int64, listingIDs []int64) ([]ListingStore, error) {
	ids, err := normalizeIDs(listingIDs, maxLookupBatch)
	if err != nil {
		return nil, err
	}
	token, err := s.accessToken(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	rows, err := s.listings.FindByConnectionAndIDs(ctx, connectionID, ids)
	if err != nil {
		return nil, fmt.Errorf("error loading listings of connection %d: %w", connectionID, err)
	}

	externalIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if id := externalID(row); id != "" {
			externalIDs = append(externalIDs, id)
		}
	}
	live, err := s.items.GetItemsOfficialStore(ctx, token, externalIDs)
	if err != nil {
		return nil, fmt.Errorf("error reading official stores from mercadolibre: %w", err)
	}

	// El filtro por tienda usa lo guardado; si guardar falla, la consulta en
	// vivo sigue siendo válida.
	if err := s.listings.SaveOfficialStores(ctx, snapshots(rows, live)); err != nil {
		log.Printf("meli official stores: connection %d: %v", connectionID, err)
	}

	result := make([]ListingStore, 0, len(rows))
	for _, row := range rows {
		id := externalID(row)
		if id == "" {
			continue
		}
		item, known := live[id]
		result = append(result, ListingStore{ListingID: row.ID, Known: known, OfficialStoreID: item.OfficialStoreID})
	}
	return result, nil
}

// Assign moves up to MaxAssignBatch listings into one Official Store. A failing
// listing never aborts the batch; each one gets its own result. Listings already
// in the store are left alone, so repeating a batch is safe.
func (s *Service) Assign(ctx context.Context, input AssignInput) (*AssignResult, error) {
	ids, err := normalizeIDs(input.ListingIDs, MaxAssignBatch)
	if err != nil {
		return nil, err
	}
	token, err := s.accessToken(ctx, input.ConnectionID)
	if err != nil {
		return nil, err
	}

	stores, err := s.stores(ctx, token)
	if err != nil {
		return nil, err
	}
	var target *Store
	for i := range stores {
		if stores[i].ID == input.OfficialStoreID {
			target = &stores[i]
		}
	}
	if target == nil {
		return nil, ErrUnknownStore
	}

	rows, err := s.listings.FindByConnectionAndIDs(ctx, input.ConnectionID, ids)
	if err != nil {
		return nil, fmt.Errorf("error loading listings of connection %d: %w", input.ConnectionID, err)
	}
	byID := make(map[int64]mysqlInfra.ChannelProductMapDTO, len(rows))
	externalIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
		if id := externalID(row); id != "" && row.Status != closedStatus {
			externalIDs = append(externalIDs, id)
		}
	}
	before, err := s.items.GetItemsOfficialStore(ctx, token, externalIDs)
	if err != nil {
		return nil, fmt.Errorf("error reading official stores from mercadolibre: %w", err)
	}

	results := make([]ListingResult, 0, len(ids))
	var updated []int // posiciones en results que MercadoLibre respondió 200
	for _, id := range ids {
		row, found := byID[id]
		if !found {
			results = append(results, ListingResult{ListingID: id, Outcome: OutcomeSkipped, Message: "la publicación no existe en esta conexión"})
			continue
		}
		result := ListingResult{ListingID: id, ExternalID: externalID(row)}
		switch {
		case result.ExternalID == "":
			result.Outcome, result.Message = OutcomeSkipped, "todavía no está publicada"
		case row.Status == closedStatus:
			result.Outcome, result.Message = OutcomeSkipped, "la publicación está cerrada"
		case inStore(before, result.ExternalID, target.ID):
			result.Outcome = OutcomeUnchanged
		case ctx.Err() != nil:
			result.Outcome, result.Message = OutcomeError, "se interrumpió el lote antes de enviarla"
		default:
			if err := s.items.UpdateItemOfficialStore(ctx, token, result.ExternalID, target.ID); err != nil {
				result.Outcome, result.Message = OutcomeError, err.Error()
				s.record(ctx, row, mysqlInfra.ListingEventError, fmt.Sprintf("no se pudo asignar la tienda oficial %q (%d): %v", target.Name, target.ID, err), input.ActorID)
			} else {
				result.Outcome = OutcomeAssigned
				updated = append(updated, len(results))
			}
		}
		results = append(results, result)
	}

	after := s.confirm(ctx, token, target, byID, results, updated, input.ActorID)

	// Lo leído antes del cambio, corregido con lo que quedó después.
	for id, item := range after {
		before[id] = item
	}
	if err := s.listings.SaveOfficialStores(context.WithoutCancel(ctx), snapshots(rows, before)); err != nil {
		log.Printf("meli official stores: connection %d: %v", input.ConnectionID, err)
	}

	return &AssignResult{Results: results}, nil
}

// confirm re-reads the listings MercadoLibre answered 200 for: it can accept the
// request and still leave the store unchanged. If the re-read itself fails the
// results stay as assigned. It returns the store each of those listings ended up
// with.
func (s *Service) confirm(ctx context.Context, token string, target *Store, byID map[int64]mysqlInfra.ChannelProductMapDTO, results []ListingResult, updated []int, actorID int64) map[string]mercadoLibreInfra.ItemOfficialStore {
	if len(updated) == 0 {
		return nil
	}
	externalIDs := make([]string, 0, len(updated))
	for _, i := range updated {
		externalIDs = append(externalIDs, results[i].ExternalID)
	}
	after, err := s.items.GetItemsOfficialStore(ctx, token, externalIDs)
	if err != nil {
		log.Printf("meli official stores: could not confirm assignment to store %d: %v", target.ID, err)
		after = make(map[string]mercadoLibreInfra.ItemOfficialStore, len(externalIDs))
		for _, id := range externalIDs {
			after[id] = mercadoLibreInfra.ItemOfficialStore{ID: id, OfficialStoreID: &target.ID}
		}
	}

	for _, i := range updated {
		result := &results[i]
		outcome, message := mysqlInfra.ListingEventSuccess, fmt.Sprintf("tienda oficial asignada: %q (%d)", target.Name, target.ID)
		if _, known := after[result.ExternalID]; known && !inStore(after, result.ExternalID, target.ID) {
			result.Outcome = OutcomeError
			result.Message = "MercadoLibre aceptó la petición pero no cambió la tienda oficial"
			outcome, message = mysqlInfra.ListingEventError, fmt.Sprintf("%s %q (%d)", result.Message, target.Name, target.ID)
		}
		s.record(ctx, byID[result.ListingID], outcome, message, actorID)
	}
	return after
}

// snapshots pairs each row with the store MercadoLibre reported for it; rows it
// didn't report are left out so their previous value stays.
func snapshots(rows []mysqlInfra.ChannelProductMapDTO, live map[string]mercadoLibreInfra.ItemOfficialStore) []mysqlInfra.ListingStoreSnapshot {
	out := make([]mysqlInfra.ListingStoreSnapshot, 0, len(rows))
	for _, row := range rows {
		id := externalID(row)
		if item, known := live[id]; known && id != "" {
			out = append(out, mysqlInfra.ListingStoreSnapshot{ListingID: row.ID, ExternalID: *row.ExternalID, OfficialStoreID: item.OfficialStoreID})
		}
	}
	return out
}

// record appends the change to the listing's history; a failure there never
// undoes a change MercadoLibre already applied.
func (s *Service) record(ctx context.Context, row mysqlInfra.ChannelProductMapDTO, outcome, message string, actorID int64) {
	mapID := row.ID
	err := s.events.Record(context.WithoutCancel(ctx), mysqlInfra.RecordListingEventInput{
		ProductID:           row.ProductID,
		ConnectionID:        row.ConnectionID,
		VehicleFitmentID:    row.VehicleFitmentID,
		ChannelProductMapID: &mapID,
		ExternalID:          externalID(row),
		Action:              mysqlInfra.ListingEventResync,
		Outcome:             outcome,
		StatusBefore:        row.Status,
		StatusAfter:         row.Status,
		Message:             fmt.Sprintf("%s (usuario %d)", message, actorID),
	})
	if err != nil {
		log.Printf("meli official stores: error recording event of listing %d: %v", row.ID, err)
	}
}

func (s *Service) stores(ctx context.Context, token string) ([]Store, error) {
	me, err := s.users.GetMe(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("error identifying the mercadolibre account: %w", err)
	}
	brands, err := s.users.GetOfficialStores(ctx, token, me.ID)
	if err != nil {
		return nil, fmt.Errorf("error listing official stores: %w", err)
	}

	stores := make([]Store, 0, len(brands))
	for _, brand := range brands {
		name := strings.TrimSpace(brand.FantasyName)
		if name == "" {
			name = strings.TrimSpace(brand.Name)
		}
		stores = append(stores, Store{ID: brand.ID, Name: name, Status: brand.Status})
	}
	return stores, nil
}

// accessToken validates that connectionID is a MercadoLibre connection and
// returns a usable token for it.
func (s *Service) accessToken(ctx context.Context, connectionID int64) (string, error) {
	if connectionID <= 0 {
		return "", ErrInvalidConnection
	}
	connection, err := s.connections.FindByID(ctx, connectionID)
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrChannelConnectionNotFound) {
			return "", ErrInvalidConnection
		}
		return "", fmt.Errorf("error loading connection %d: %w", connectionID, err)
	}
	channel, err := s.channels.FindByID(ctx, connection.ChannelID)
	if err != nil {
		return "", fmt.Errorf("error loading channel %d: %w", connection.ChannelID, err)
	}
	if !strings.EqualFold(strings.TrimSpace(channel.Code), mercadoLibreChannelCode) {
		return "", ErrNotMercadoLibre
	}
	token, err := s.tokens.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return "", fmt.Errorf("error getting mercadolibre access token: %w", err)
	}
	return token, nil
}

// normalizeIDs drops repeated ids and rejects an empty, non-positive or
// oversized list.
func normalizeIDs(ids []int64, max int) ([]int64, error) {
	seen := make(map[int64]bool, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, fmt.Errorf("%w: id %d", ErrInvalidListings, id)
		}
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("%w: está vacía", ErrInvalidListings)
	}
	if len(unique) > max {
		return nil, fmt.Errorf("%w: máximo %d por lote", ErrInvalidListings, max)
	}
	return unique, nil
}

func externalID(row mysqlInfra.ChannelProductMapDTO) string {
	if row.ExternalID == nil {
		return ""
	}
	return strings.TrimSpace(*row.ExternalID)
}

func inStore(items map[string]mercadoLibreInfra.ItemOfficialStore, externalID string, storeID int64) bool {
	item, known := items[externalID]
	return known && item.OfficialStoreID != nil && *item.OfficialStoreID == storeID
}
