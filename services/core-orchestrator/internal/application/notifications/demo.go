package notifications

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	channelListingsApp "core-orchestrator/internal/application/channel_listings"
)

// Demostración del resumen diario: un administrador elige destinatario y hora
// para comprobar el recorrido completo (horario → consulta → cola → Telegram)
// sin tocar el resumen real.

// demoWindow usa el periodo máximo, para que normalmente tenga contenido.
const demoWindow = summaryMaxWindow

var (
	// ErrSummaryNotSelected: la demo exige lo mismo que el resumen real.
	ErrSummaryNotSelected = errors.New("the user cannot receive the stock summary")
	ErrInvalidDemoTime    = errors.New("demo time must be HH:MM")
	// ErrDemoTimePassed: la solicitud vive en memoria, así que solo se admite
	// una hora de hoy que aún no llegue.
	ErrDemoTimePassed = errors.New("demo time has already passed today")
)

// DemoUser es alguien que hoy puede recibir el resumen.
type DemoUser struct {
	ID               int64  `json:"id"`
	Username         string `json:"username"`
	TelegramUsername string `json:"telegramUsername"`
}

type DemoRequest struct {
	UserID       int64     `json:"userId"`
	Username     string    `json:"username"`
	ScheduledFor time.Time `json:"scheduledFor"`
}

type DemoOptions struct {
	Timezone string        `json:"timezone"`
	Users    []DemoUser    `json:"users"`
	Pending  []DemoRequest `json:"pending"`
}

type pendingDemo struct {
	username string
	at       time.Time
}

// summaryAudience son los ids de quienes hoy recibirían el resumen; con
// onlyUserID > 0, solo se pregunta por ese usuario.
func (s *Service) summaryAudience(ctx context.Context, onlyUserID int64) ([]int64, error) {
	var users []int64
	err := s.inUnit(ctx, func(tx unit) error {
		var err error
		users, err = s.audience(ctx, tx, notice{notificationType: TypeStockPauseSummary, onlyUserID: onlyUserID})
		return err
	})
	return users, err
}

// GetSummaryDemoOptions: destinatarios posibles y demos pendientes.
func (s *Service) GetSummaryDemoOptions(ctx context.Context) (*DemoOptions, error) {
	settings, err := s.settings.Get(ctx)
	if err != nil {
		return nil, err
	}
	options := &DemoOptions{Timezone: settings.Timezone, Users: []DemoUser{}, Pending: s.pendingDemos()}

	ids, err := s.summaryAudience(ctx, 0)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		link, err := s.links.FindByUserID(ctx, id)
		if err != nil {
			return nil, err
		}
		if link != nil {
			options.Users = append(options.Users, DemoUser{ID: id, Username: link.Username, TelegramUsername: link.TelegramUsername})
		}
	}
	return options, nil
}

func (s *Service) pendingDemos() []DemoRequest {
	s.demoMu.Lock()
	defer s.demoMu.Unlock()
	requests := make([]DemoRequest, 0, len(s.demos))
	for userID, demo := range s.demos {
		requests = append(requests, DemoRequest{UserID: userID, Username: demo.username, ScheduledFor: demo.at})
	}
	sort.Slice(requests, func(i, j int) bool { return requests[i].ScheduledFor.Before(requests[j].ScheduledFor) })
	return requests
}

// ScheduleSummaryDemo programa para hoy, a la hora indicada en la zona
// configurada, una demostración solo para ese usuario. La ejecuta el mismo
// proceso que envía el resumen diario. Una nueva solicitud para el mismo usuario
// reemplaza la anterior; un reinicio las descarta.
func (s *Service) ScheduleSummaryDemo(ctx context.Context, userID int64, timeOfDay string) (*DemoRequest, error) {
	settings, err := s.settings.Get(ctx)
	if err != nil {
		return nil, err
	}
	if !settings.IsEnabled || settings.BotTokenEncrypted == "" {
		return nil, ErrUnavailable
	}
	location, err := time.LoadLocation(settings.Timezone)
	if err != nil {
		return nil, fmt.Errorf("loading timezone %q: %w", settings.Timezone, err)
	}
	clock, err := time.Parse("15:04", timeOfDay)
	if err != nil {
		return nil, ErrInvalidDemoTime
	}
	today := s.now().In(location)
	due := time.Date(today.Year(), today.Month(), today.Day(), clock.Hour(), clock.Minute(), 0, 0, location)
	if !due.After(today) {
		return nil, ErrDemoTimePassed
	}

	// Se comprueba antes, para no dejar esperando una demo que no podría llegar.
	if userID <= 0 {
		return nil, ErrSummaryNotSelected
	}
	eligible, err := s.summaryAudience(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(eligible) == 0 {
		return nil, ErrSummaryNotSelected
	}
	link, err := s.links.FindByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if link == nil {
		return nil, ErrSummaryNotSelected
	}

	s.demoMu.Lock()
	defer s.demoMu.Unlock()
	if s.demos == nil {
		s.demos = map[int64]pendingDemo{}
	}
	s.demos[userID] = pendingDemo{username: link.Username, at: due}
	log.Printf("notifications: demo del resumen programada para el usuario %d a las %s", userID, due.Format(time.RFC3339))
	return &DemoRequest{UserID: userID, Username: link.Username, ScheduledFor: due}, nil
}

// takeDueDemos saca las demos a las que ya les llegó la hora.
func (s *Service) takeDueDemos() map[int64]time.Time {
	s.demoMu.Lock()
	defer s.demoMu.Unlock()
	due := map[int64]time.Time{}
	for userID, demo := range s.demos {
		if !demo.at.After(s.now()) {
			due[userID] = demo.at
			delete(s.demos, userID)
		}
	}
	return due
}

// runDueDemos ejecuta las demos pendientes igual que una tarea programada: queda
// registrada en ecom_scheduled_job_runs con su propio código, sin periodo, así
// que no afecta al resumen real.
func (s *Service) runDueDemos(ctx context.Context) error {
	var failures []error
	for userID, at := range s.takeDueDemos() {
		jobCode := fmt.Sprintf("stock_summary_demo:%d", userID)
		err := s.runSlot(ctx, jobCode, at.In(time.Local), summaryRetryDelay, func(ctx context.Context) (jobWindow, error) {
			return jobWindow{}, s.sendSummaryDemo(ctx, userID, at)
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("demo del usuario %d: %w", userID, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Service) sendSummaryDemo(ctx context.Context, userID int64, at time.Time) error {
	listings, err := s.stockPauses.StockPausedListings(ctx, demoWindow, channelListingsApp.MarketplaceOutOfStockPauseMessage)
	if err != nil {
		return err
	}
	products := groupPausedProducts(listings)

	var n notice
	if len(products) == 0 {
		n = notice{
			notificationType: TypeStockPauseSummary,
			text:             "No hay pausas por falta de stock en las últimas 72 horas.",
		}
	} else {
		n = stockSummaryNotice(products)
	}
	n.onlyUserID = userID
	n.text = "🧪 DEMO del resumen programado (últimas 72 horas). No afecta al resumen real.\n\n" + n.text

	recipients := 0
	err = s.inUnit(ctx, func(tx unit) error {
		users, err := s.audience(ctx, tx, n)
		if err != nil {
			return err
		}
		recipients = len(users)
		return s.enqueue(ctx, tx, fmt.Sprintf("stock_demo:%d", at.Unix()), n)
	})
	if err != nil {
		return err
	}
	log.Printf("notifications: demo del resumen del usuario %d: %d producto(s), %d destinatario(s)", userID, len(products), recipients)
	return nil
}
