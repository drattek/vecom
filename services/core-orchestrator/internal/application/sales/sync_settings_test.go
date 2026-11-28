package sales

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

type fakeSettingsStore struct {
	saved   *mysqlInfra.SaleSyncSettingsDTO
	findErr error
	saveErr error
}

func (f *fakeSettingsStore) Find(context.Context) (*mysqlInfra.SaleSyncSettingsDTO, error) {
	return f.saved, f.findErr
}

func (f *fakeSettingsStore) Save(_ context.Context, settings mysqlInfra.SaleSyncSettingsDTO, _ int64) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved = &settings
	return nil
}

func newSettingsService(store *fakeSettingsStore, envEnabled bool) *SyncService {
	return &SyncService{settings: store, config: Config{Enabled: envEnabled}.withDefaults(), running: map[int64]bool{}}
}

func TestSettingsPrecedence(t *testing.T) {
	store := &fakeSettingsStore{}
	service := newSettingsService(store, true)
	ctx := context.Background()

	got, err := service.Settings(ctx)
	if err != nil || !got.Enabled || got.Interval != 4*time.Hour || got.Source != SettingsFromEnvironment {
		t.Fatalf("without saved settings the environment rules: %+v %v", got, err)
	}

	// Lo guardado manda, también para apagar lo que el entorno enciende.
	store.saved = &mysqlInfra.SaleSyncSettingsDTO{IsEnabled: false, IntervalMinutes: 60}
	got, err = service.Settings(ctx)
	if err != nil || got.Enabled || got.Interval != time.Hour || got.Source != SettingsFromDashboard {
		t.Fatalf("saved settings must rule: %+v %v", got, err)
	}
}

func TestUpdateSettingsEnablesWithoutEnvironment(t *testing.T) {
	store := &fakeSettingsStore{}
	service := newSettingsService(store, false)

	got, err := service.UpdateSettings(context.Background(), true, 2*time.Hour, 1)

	if err != nil || !got.Enabled || got.Interval != 2*time.Hour || got.Source != SettingsFromDashboard {
		t.Fatalf("got %+v %v", got, err)
	}
	if store.saved.IntervalMinutes != 120 {
		t.Errorf("saved = %+v", store.saved)
	}
}

func TestUpdateSettingsRejectsInvalidInterval(t *testing.T) {
	store := &fakeSettingsStore{}
	service := newSettingsService(store, false)

	for _, interval := range []time.Duration{0, time.Minute, 25 * time.Hour} {
		if _, err := service.UpdateSettings(context.Background(), true, interval, 1); !errors.Is(err, ErrInvalidSyncInterval) {
			t.Errorf("%s: err = %v", interval, err)
		}
	}
	if store.saved != nil {
		t.Errorf("nothing must be saved: %+v", store.saved)
	}
}

// Apagada o sin poder leer la configuración, la revisión periódica no consulta
// conexiones: el servicio no tiene repositorio de estado y fallaría si lo hiciera.
func TestPeriodicCheckDoesNothingUnlessEnabled(t *testing.T) {
	cases := map[string]*fakeSettingsStore{
		"disabled":   {saved: &mysqlInfra.SaleSyncSettingsDTO{IsEnabled: false, IntervalMinutes: 60}},
		"unreadable": {findErr: errors.New("database down")},
	}
	for name, store := range cases {
		t.Run(name, func(t *testing.T) {
			service := newSettingsService(store, true)
			var wg sync.WaitGroup
			var lastLog string

			service.checkDue(context.Background(), &wg, &lastLog)

			if lastLog == "" {
				t.Error("the state must be logged")
			}
		})
	}
}
