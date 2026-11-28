package notifications

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"core-orchestrator/internal/domain"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

func onePausedProduct() []mysqlInfra.ProductListingDTO {
	return []mysqlInfra.ProductListingDTO{
		productListing(1, "ML Cuenta 1", "MLM111", "Filtro", "paused", zeroStockReason),
	}
}

// El caso real: la primera ejecución corrió antes de que nadie activara el aviso.
func TestStockSummaryKeepsPeriodWhileNobodyCanReceiveIt(t *testing.T) {
	service, store, _ := newEventService()
	jobs := newFakeJobs()
	source := &fakeStockPauses{listings: onePausedProduct()}
	service.jobs, service.stockPauses = jobs, source
	now := testNow
	service.now = func() time.Time { return now }
	admin := store.recipients
	store.recipients = nil

	window, err := service.sendStockPauseSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !window.to.Equal(*window.from) || !window.from.Equal(testNow.Add(-24*time.Hour)) {
		t.Fatalf("the period must not advance: %s → %s", window.from, window.to)
	}

	// Al día siguiente ya hay quien lo reciba: se revisa desde el mismo punto.
	jobs.windowEnd = window.to
	store.recipients = admin
	now = now.Add(24 * time.Hour)
	window, err = service.sendStockPauseSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if got := source.windows[len(source.windows)-1]; got != 48*time.Hour {
		t.Errorf("window = %s, want the 24h that were held plus the new day", got)
	}
	if !window.to.Equal(now) {
		t.Errorf("once sent the period advances: %s", window.to)
	}
	assertMessages(t, store, "SKU-1")
}

func TestStockSummaryAdvancesWhenThereIsNothingToReport(t *testing.T) {
	service, store, _ := newEventService()
	service.jobs, service.stockPauses = newFakeJobs(), &fakeStockPauses{}
	store.recipients = nil

	window, err := service.sendStockPauseSummary(context.Background())

	if err != nil || !window.to.Equal(testNow) {
		t.Fatalf("window = %+v err = %v", window, err)
	}
}

func updateSummaryTime(t *testing.T, service *Service, value string) {
	t.Helper()
	if _, err := service.UpdateSettings(context.Background(), UpdateSettingsInput{
		IsEnabled: true, DailySummaryTime: value, ErpSilenceHours: 36, ConnectionCheckMinutes: 60,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestChangingTheSummaryTimeDoesNotRunAPastSlot(t *testing.T) {
	// testNow es 12:00 UTC.
	cases := map[string]time.Time{
		// Aún no llega hoy: el pasado más reciente es el de ayer.
		"12:30": time.Date(2026, 11, 24, 12, 30, 0, 0, time.UTC),
		// Ya pasó hoy.
		"11:00": time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC),
	}
	for newTime, pastSlot := range cases {
		t.Run(newTime, func(t *testing.T) {
			service, _, _ := newEventService()
			jobs := newFakeJobs()
			service.jobs = jobs

			updateSummaryTime(t, service, newTime)

			runs := 0
			run := func(slot time.Time) {
				if err := service.runSlot(context.Background(), jobStockPauseSummary, slot.In(time.Local), time.Minute,
					func(context.Context) (jobWindow, error) { runs++; return jobWindow{}, nil }); err != nil {
					t.Fatal(err)
				}
			}
			run(pastSlot)
			if runs != 0 {
				t.Fatal("the past slot must not run")
			}
			if jobs.windowEnd != nil {
				t.Error("skipping a slot must not move the period")
			}
			run(pastSlot.Add(24 * time.Hour))
			if runs != 1 {
				t.Error("the next slot must run")
			}
		})
	}
}

func TestSavingWithoutChangingTheTimeSkipsNothing(t *testing.T) {
	service, _, _ := newEventService()
	jobs := newFakeJobs()
	service.jobs = jobs

	updateSummaryTime(t, service, "08:00")

	if len(jobs.done) != 0 {
		t.Errorf("skipped = %v", jobs.done)
	}
}

// ---- Demo -------------------------------------------------------------------

type demoLinks struct {
	linkStore
	names map[int64]string
}

func (d demoLinks) FindByUserID(_ context.Context, id int64) (*mysqlInfra.TelegramLinkDTO, error) {
	name, ok := d.names[id]
	if !ok {
		return nil, nil
	}
	return &mysqlInfra.TelegramLinkDTO{UserID: id, Username: name}, nil
}

// newDemoService: la zona es UTC y son las 12:00. Pueden recibir el resumen ana
// (1) y beto (2).
func newDemoService(t *testing.T) (*Service, *memoryStore, *fakeJobs, *time.Time) {
	t.Helper()
	service, store, _ := newEventService()
	jobs := newFakeJobs()
	service.jobs = jobs
	service.stockPauses = &fakeStockPauses{listings: onePausedProduct()}
	service.links = demoLinks{names: map[int64]string{1: "ana", 2: "beto"}}
	store.recipients = []mysqlInfra.NotificationRecipientDTO{
		{UserID: 1, Role: domain.AdminRole}, {UserID: 2, Role: domain.AdminRole},
	}
	now := testNow
	service.now = func() time.Time { return now }
	return service, store, jobs, &now
}

func TestSummaryDemoOptionsListEligibleUsersAndPending(t *testing.T) {
	service, _, _, _ := newDemoService(t)
	if _, err := service.ScheduleSummaryDemo(context.Background(), 2, "12:30"); err != nil {
		t.Fatal(err)
	}
	// Reprogramar al mismo usuario reemplaza la anterior.
	if _, err := service.ScheduleSummaryDemo(context.Background(), 2, "12:45"); err != nil {
		t.Fatal(err)
	}

	options, err := service.GetSummaryDemoOptions(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(options.Users) != 2 || options.Users[1].Username != "beto" {
		t.Errorf("users = %+v", options.Users)
	}
	if len(options.Pending) != 1 || options.Pending[0].Username != "beto" || options.Pending[0].ScheduledFor.Minute() != 45 {
		t.Errorf("pending = %+v", options.Pending)
	}
}

func TestSummaryDemoRunsAtTheChosenTimeOnlyForTheChosenUser(t *testing.T) {
	service, store, jobs, now := newDemoService(t)

	request, err := service.ScheduleSummaryDemo(context.Background(), 2, "12:30")
	if err != nil {
		t.Fatal(err)
	}
	if !request.ScheduledFor.Equal(testNow.Add(30*time.Minute)) || request.Username != "beto" {
		t.Fatalf("request = %+v", request)
	}
	run := func() {
		if err := service.runDueDemos(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	*now = testNow.Add(29 * time.Minute)
	run()
	assertMessages(t, store)

	*now = testNow.Add(30 * time.Minute)
	run()
	run()

	assertMessages(t, store, "DEMO del resumen programado")
	delivery := store.deliveries[0]
	if delivery.UserID != 2 || !strings.Contains(delivery.Message, "SKU-1") {
		t.Errorf("delivery = %+v", delivery)
	}
	if jobs.windowEnd != nil {
		t.Error("the demo must not move the real period")
	}
}

func TestSummaryDemoWithoutPausesStillSends(t *testing.T) {
	service, store, _, now := newDemoService(t)
	service.stockPauses = &fakeStockPauses{}

	if _, err := service.ScheduleSummaryDemo(context.Background(), 1, "12:01"); err != nil {
		t.Fatal(err)
	}
	*now = testNow.Add(2 * time.Minute)
	if err := service.runDueDemos(context.Background()); err != nil {
		t.Fatal(err)
	}

	assertMessages(t, store, "No hay pausas")
}

func TestSummaryDemoValidation(t *testing.T) {
	cases := []struct {
		name   string
		userID int64
		at     string
		want   error
	}{
		{"user who cannot receive it", 9, "13:00", ErrSummaryNotSelected},
		{"no user", 0, "13:00", ErrSummaryNotSelected},
		{"time already passed", 1, "11:59", ErrDemoTimePassed},
		{"current time", 1, "12:00", ErrDemoTimePassed},
		{"bad time", 1, "mediodía", ErrInvalidDemoTime},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, _, _, _ := newDemoService(t)
			if _, err := service.ScheduleSummaryDemo(context.Background(), tc.userID, tc.at); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if len(service.pendingDemos()) != 0 {
				t.Error("nothing must be scheduled")
			}
		})
	}
}
