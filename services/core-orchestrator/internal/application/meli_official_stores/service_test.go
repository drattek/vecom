package meli_official_stores

import (
	"context"
	"errors"
	"fmt"
	"testing"

	mercadoLibreInfra "core-orchestrator/internal/infrastructure/marketplace/mercadolibre"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

type fakeDeps struct {
	channelCode string
	rows        []mysqlInfra.ChannelProductMapDTO
	stores      map[string]int64 // externalID -> tienda actual
	rejected    map[string]bool  // PUT que falla
	ignored     map[string]bool  // PUT que responde 200 sin cambiar nada
	puts        []string
	events      []mysqlInfra.RecordListingEventInput
	saved       map[int64]*int64 // fila -> tienda guardada
}

func (f *fakeDeps) FindPublicationsForStoreRead(_ context.Context, _, afterID int64, _ bool, limit int) ([]mysqlInfra.ChannelProductMapDTO, error) {
	var out []mysqlInfra.ChannelProductMapDTO
	for _, r := range f.rows {
		if r.ID > afterID && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeDeps) OfficialStoreSyncStatus(context.Context, int64) (mysqlInfra.ListingStoreSyncStatus, error) {
	return mysqlInfra.ListingStoreSyncStatus{}, nil
}
func (f *fakeDeps) SaveOfficialStores(_ context.Context, snapshots []mysqlInfra.ListingStoreSnapshot) error {
	if f.saved == nil {
		f.saved = map[int64]*int64{}
	}
	for _, s := range snapshots {
		f.saved[s.ListingID] = s.OfficialStoreID
	}
	return nil
}

func (f *fakeDeps) EnsureValidAccessToken(context.Context, int64) (string, error) { return "t", nil }
func (f *fakeDeps) GetMe(context.Context, string) (*mercadoLibreInfra.Me, error) {
	return &mercadoLibreInfra.Me{ID: 1}, nil
}
func (f *fakeDeps) GetOfficialStores(context.Context, string, int64) ([]mercadoLibreInfra.OfficialStore, error) {
	return []mercadoLibreInfra.OfficialStore{{ID: 10, FantasyName: "Tienda", Status: "active"}}, nil
}
func (f *fakeDeps) GetItemsOfficialStore(_ context.Context, _ string, ids []string) (map[string]mercadoLibreInfra.ItemOfficialStore, error) {
	out := map[string]mercadoLibreInfra.ItemOfficialStore{}
	for _, id := range ids {
		item := mercadoLibreInfra.ItemOfficialStore{ID: id}
		if store, ok := f.stores[id]; ok {
			item.OfficialStoreID = &store
		}
		out[id] = item
	}
	return out, nil
}
func (f *fakeDeps) UpdateItemOfficialStore(_ context.Context, _, id string, store int64) error {
	f.puts = append(f.puts, id)
	if f.rejected[id] {
		return errors.New("rechazado")
	}
	if !f.ignored[id] {
		f.stores[id] = store
	}
	return nil
}
func (f *fakeDeps) FindByConnectionAndIDs(context.Context, int64, []int64) ([]mysqlInfra.ChannelProductMapDTO, error) {
	return f.rows, nil
}
func (f *fakeDeps) Record(_ context.Context, in mysqlInfra.RecordListingEventInput) error {
	f.events = append(f.events, in)
	return nil
}

type fakeConnections struct{}

func (fakeConnections) FindByID(context.Context, int64) (*mysqlInfra.ChannelConnectionDTO, error) {
	return &mysqlInfra.ChannelConnectionDTO{ID: 1, ChannelID: 2}, nil
}

type fakeChannels struct{ deps *fakeDeps }

func (c fakeChannels) FindByID(context.Context, int64) (*mysqlInfra.ChannelDTO, error) {
	return &mysqlInfra.ChannelDTO{ID: 2, Code: c.deps.channelCode}, nil
}

func newTestService(deps *fakeDeps) *Service {
	return NewService(deps, deps, deps, fakeConnections{}, fakeChannels{deps}, deps, deps)
}

func row(id int64, externalID, status string) mysqlInfra.ChannelProductMapDTO {
	dto := mysqlInfra.ChannelProductMapDTO{ID: id, ProductID: id, ConnectionID: 1, Status: status}
	if externalID != "" {
		dto.ExternalID = &externalID
	}
	return dto
}

func TestAssignReportsEachListing(t *testing.T) {
	deps := &fakeDeps{
		channelCode: "MERCADOLIBRE",
		rows: []mysqlInfra.ChannelProductMapDTO{
			row(1, "MLM1", "synced"), row(2, "MLM2", "synced"), row(3, "MLM3", "closed"),
			row(4, "", "pending"), row(5, "MLM5", "synced"), row(6, "MLM6", "paused"),
		},
		stores:   map[string]int64{"MLM2": 10},
		rejected: map[string]bool{"MLM5": true},
		ignored:  map[string]bool{"MLM6": true},
	}

	result, err := newTestService(deps).Assign(context.Background(), AssignInput{
		ConnectionID: 1, OfficialStoreID: 10, ListingIDs: []int64{1, 2, 3, 4, 5, 6, 7, 1}, ActorID: 9,
	})
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}

	want := []string{OutcomeAssigned, OutcomeUnchanged, OutcomeSkipped, OutcomeSkipped, OutcomeError, OutcomeError, OutcomeSkipped}
	if len(result.Results) != len(want) {
		t.Fatalf("results = %d, want %d", len(result.Results), len(want))
	}
	for i, outcome := range want {
		if result.Results[i].Outcome != outcome {
			t.Errorf("listing %d: outcome = %s, want %s", result.Results[i].ListingID, result.Results[i].Outcome, outcome)
		}
	}
	if len(deps.puts) != 3 {
		t.Errorf("puts = %v, want only MLM1, MLM5 y MLM6", deps.puts)
	}
	if len(deps.events) != 3 {
		t.Errorf("events = %d, want 3", len(deps.events))
	}
	// Se guarda lo que realmente quedó en MercadoLibre.
	for id, inTarget := range map[int64]bool{1: true, 2: true, 5: false, 6: false} {
		store, saved := deps.saved[id]
		if !saved || (store != nil) != inTarget {
			t.Errorf("listing %d: guardada=%v tienda=%v, want enTienda=%v", id, saved, store, inTarget)
		}
	}
}

func TestReadBatchWalksAllPublications(t *testing.T) {
	deps := &fakeDeps{channelCode: "MERCADOLIBRE", stores: map[string]int64{"MLM1": 10}}
	for id := int64(1); id <= readBatchSize+1; id++ {
		deps.rows = append(deps.rows, row(id, fmt.Sprintf("MLM%d", id), "synced"))
	}
	service := newTestService(deps)

	first, err := service.ReadBatch(context.Background(), 1, 0, true)
	if err != nil {
		t.Fatalf("ReadBatch: %v", err)
	}
	if first.Processed != readBatchSize || first.Done || first.NextAfterID != readBatchSize {
		t.Fatalf("primer bloque = %+v", first)
	}
	second, err := service.ReadBatch(context.Background(), 1, first.NextAfterID, true)
	if err != nil {
		t.Fatalf("ReadBatch: %v", err)
	}
	if second.Processed != 1 || !second.Done {
		t.Fatalf("segundo bloque = %+v", second)
	}
	if len(deps.saved) != readBatchSize+1 || deps.saved[1] == nil || deps.saved[2] != nil {
		t.Errorf("guardadas = %d", len(deps.saved))
	}
}

func TestAssignRejectsInvalidRequests(t *testing.T) {
	tooMany := make([]int64, MaxAssignBatch+1)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	cases := []struct {
		name    string
		channel string
		store   int64
		ids     []int64
		want    error
	}{
		{"más de 100", "MERCADOLIBRE", 10, tooMany, ErrInvalidListings},
		{"vacío", "MERCADOLIBRE", 10, nil, ErrInvalidListings},
		{"tienda ajena", "MERCADOLIBRE", 99, []int64{1}, ErrUnknownStore},
		{"otro canal", "ODOO", 10, []int64{1}, ErrNotMercadoLibre},
	}
	for _, c := range cases {
		deps := &fakeDeps{channelCode: c.channel, stores: map[string]int64{}}
		_, err := newTestService(deps).Assign(context.Background(), AssignInput{ConnectionID: 1, OfficialStoreID: c.store, ListingIDs: c.ids})
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		if len(deps.puts) != 0 {
			t.Errorf("%s: no debió enviar cambios", c.name)
		}
	}
}
