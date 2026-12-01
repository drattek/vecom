// Package questions importa las preguntas de compradores de MercadoLibre (solo
// lectura) y las expone a la vista "Preguntas". Ver ADR 0013.
package questions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
	"core-orchestrator/internal/shared/safe"
)

const (
	// channelCode: por ahora solo MercadoLibre permite consultar preguntas.
	channelCode = "MERCADOLIBRE"

	// initialDays es la antigüedad de las preguntas ya atendidas que trae la
	// primera carga. Las pendientes se traen todas.
	initialDays = 30
	// overlap cubre las preguntas que MercadoLibre publica con retraso.
	overlap = time.Hour

	lockDuration      = 10 * time.Minute
	lockRenewInterval = 2 * time.Minute
	dueCheckInterval  = time.Minute
	// retryAfterStart evita reintentar sin pausa una conexión que falla.
	retryAfterStart   = 30 * time.Minute
	finishTimeout     = 15 * time.Second
	manualQueueLength = 50
)

var (
	ErrConnectionNotSyncable = errors.New("la conexión no existe, está inactiva o no es de MercadoLibre")
	ErrSyncAlreadyRunning    = errors.New("ya hay una sincronización en curso para esa conexión")
	ErrSyncQueueFull         = errors.New("hay demasiadas sincronizaciones en espera")

	errLockLost = errors.New("se perdió el bloqueo de la conexión")
)

type stateStore interface {
	Ensure(ctx context.Context, connectionID int64, floorAt time.Time) error
	Find(ctx context.Context, connectionID int64) (*mysqlInfra.SaleSyncStateDTO, error)
	AcquireLock(ctx context.Context, connectionID int64, token string, now, until time.Time) (bool, error)
	RenewLock(ctx context.Context, connectionID int64, token string, until time.Time) (bool, error)
	Finish(ctx context.Context, connectionID int64, token string, now time.Time, result mysqlInfra.SaleSyncResult) error
	ListStatus(ctx context.Context, channelCodes []string, now time.Time) ([]mysqlInfra.SaleSyncStatusDTO, error)
}

type syncRequest struct {
	connectionID int64
	actorID      *int64
}

// SyncService ejecuta las corridas: bloqueo, cursor y guardado.
type SyncService struct {
	state    stateStore
	settings settingsStore
	importer *importer

	requests chan syncRequest
	mu       sync.Mutex
	running  map[int64]bool
}

func NewSyncService(
	questionsRepository *mysqlInfra.QuestionsRepository,
	salesRepository *mysqlInfra.SalesRepository,
	stateRepository *mysqlInfra.SaleSyncStateRepository,
	settingsRepository *mysqlInfra.SaleSyncSettingsRepository,
	api MarketplaceAPI,
) *SyncService {
	return &SyncService{
		state:    stateRepository,
		settings: settingsRepository,
		importer: &importer{store: questionsRepository, products: salesRepository, api: api, now: time.Now},
		requests: make(chan syncRequest, manualQueueLength),
		running:  make(map[int64]bool),
	}
}

// Status lista las conexiones de MercadoLibre y su última corrida.
func (s *SyncService) Status(ctx context.Context) ([]mysqlInfra.SaleSyncStatusDTO, error) {
	statuses, err := s.state.ListStatus(ctx, []string{channelCode}, time.Now())
	if err != nil {
		return nil, err
	}
	for i := range statuses {
		if s.isRunning(statuses[i].ConnectionID) {
			statuses[i].Running = true
		}
	}
	return statuses, nil
}

// Request encola una sincronización inmediata de una conexión, o de todas las
// activas si connectionID es 0. Devuelve las conexiones encoladas.
func (s *SyncService) Request(ctx context.Context, connectionID int64, actorID *int64) ([]int64, error) {
	statuses, err := s.Status(ctx)
	if err != nil {
		return nil, err
	}
	targets := make([]int64, 0, len(statuses))
	found := false
	for _, status := range statuses {
		if !status.Active || (connectionID != 0 && status.ConnectionID != connectionID) {
			continue
		}
		found = true
		if !status.Running {
			targets = append(targets, status.ConnectionID)
		}
	}
	if !found {
		return nil, ErrConnectionNotSyncable
	}
	if len(targets) == 0 {
		return nil, ErrSyncAlreadyRunning
	}

	for _, id := range targets {
		select {
		case s.requests <- syncRequest{connectionID: id, actorID: actorID}:
		default:
			return nil, ErrSyncQueueFull
		}
	}
	return targets, nil
}

// Start atiende las solicitudes manuales y revisa cada minuto si toca una
// corrida periódica. La configuración se lee en cada revisión, así que
// cambiarla no requiere reiniciar. Bloquea hasta que ctx se cancela y las
// corridas en curso terminan: ejecutar con `go safe.Supervise(...)`.
func (s *SyncService) Start(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()

	ticker := time.NewTicker(dueCheckInterval)
	defer ticker.Stop()

	var lastLog string
	s.checkDue(ctx, &wg, &lastLog)

	for {
		select {
		case <-ctx.Done():
			return
		case request := <-s.requests:
			s.launch(ctx, &wg, request)
		case <-ticker.C:
			s.checkDue(ctx, &wg, &lastLog)
		}
	}
}

// checkDue lanza las corridas que tocan, si están activadas. lastLog evita
// repetir en el log un estado que no cambió.
func (s *SyncService) checkDue(ctx context.Context, wg *sync.WaitGroup, lastLog *string) {
	settings, err := s.Settings(ctx)
	message := settings.describe()
	if err != nil {
		message = fmt.Sprintf("questions sync: no se pudo leer la configuración: %v", err)
	}
	if message != *lastLog {
		*lastLog = message
		log.Print(message)
	}
	if err != nil || !settings.Enabled {
		return
	}

	statuses, err := s.Status(ctx)
	if err != nil {
		log.Printf("questions sync: no se pudo leer el estado de las conexiones: %v", err)
		return
	}
	now := time.Now()
	for _, status := range statuses {
		if status.Active && !status.Running && isDue(status.LastSuccessAt, status.LastStartedAt, now, settings.Interval) {
			s.launch(ctx, wg, syncRequest{connectionID: status.ConnectionID})
		}
	}
}

// isDue: toca correr si el último éxito es más antiguo que el intervalo y no
// se intentó hace poco.
func isDue(lastSuccess, lastStarted *time.Time, now time.Time, interval time.Duration) bool {
	if lastSuccess != nil && now.Sub(*lastSuccess) < interval {
		return false
	}
	pause := min(retryAfterStart, interval)
	return lastStarted == nil || now.Sub(*lastStarted) >= pause
}

func (s *SyncService) isRunning(connectionID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[connectionID]
}

func (s *SyncService) launch(ctx context.Context, wg *sync.WaitGroup, request syncRequest) {
	s.mu.Lock()
	if s.running[request.connectionID] {
		s.mu.Unlock()
		return
	}
	s.running[request.connectionID] = true
	s.mu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, request.connectionID)
			s.mu.Unlock()
		}()
		safe.Do(fmt.Sprintf("questions sync conexión %d", request.connectionID), func() {
			if err := s.syncConnection(ctx, request.connectionID, request.actorID); err != nil {
				log.Printf("questions sync: conexión %d: %v", request.connectionID, err)
			}
		})
	}()
}

func (s *SyncService) isSyncable(ctx context.Context, connectionID int64) (bool, error) {
	statuses, err := s.state.ListStatus(ctx, []string{channelCode}, time.Now())
	if err != nil {
		return false, err
	}
	for _, status := range statuses {
		if status.ConnectionID == connectionID {
			return status.Active, nil
		}
	}
	return false, nil
}

func newLockToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generando el token de bloqueo: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

func (s *SyncService) syncConnection(ctx context.Context, connectionID int64, actorID *int64) error {
	syncable, err := s.isSyncable(ctx, connectionID)
	if err != nil {
		return err
	}
	if !syncable {
		return ErrConnectionNotSyncable
	}

	startedAt := time.Now()
	if err := s.state.Ensure(ctx, connectionID, startedAt.AddDate(0, 0, -initialDays)); err != nil {
		return err
	}
	token, err := newLockToken()
	if err != nil {
		return err
	}
	acquired, err := s.state.AcquireLock(ctx, connectionID, token, startedAt, startedAt.Add(lockDuration))
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}

	runCtx, cancelRun := context.WithCancelCause(ctx)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		safe.Do("questions sync heartbeat", func() { s.keepLock(runCtx, cancelRun, connectionID, token) })
	}()

	var result mysqlInfra.SaleSyncResult
	// Finish corre también si la corrida entra en panic o se cancela.
	defer func() {
		cancelRun(nil)
		<-heartbeatDone
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
		defer cancel()
		if err := s.state.Finish(finishCtx, connectionID, token, time.Now(), result); err != nil {
			log.Printf("questions sync: conexión %d: no se pudo cerrar la corrida: %v", connectionID, err)
		}
	}()

	interrupted := "la corrida se interrumpió"
	result.Error = &interrupted

	result = s.run(runCtx, connectionID, startedAt, actorID)
	log.Printf("questions sync: conexión %d terminada: %d guardada(s), %d con error, cursor avanzó=%t, duración %s",
		connectionID, result.SavedCount, result.FailedCount, result.CursorAt != nil, time.Since(startedAt).Round(time.Second))
	return nil
}

func (s *SyncService) keepLock(ctx context.Context, cancel context.CancelCauseFunc, connectionID int64, token string) {
	ticker := time.NewTicker(lockRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			owned, err := s.state.RenewLock(ctx, connectionID, token, time.Now().Add(lockDuration))
			if err != nil {
				log.Printf("questions sync: conexión %d: no se pudo renovar el bloqueo: %v", connectionID, err)
				continue
			}
			if !owned {
				cancel(errLockLost)
				return
			}
		}
	}
}

// run importa y arma el cierre de la corrida. El cursor solo avanza (a la hora
// de inicio) si la búsqueda se recorrió y se guardó completa.
func (s *SyncService) run(ctx context.Context, connectionID int64, startedAt time.Time, actorID *int64) mysqlInfra.SaleSyncResult {
	failure := func(err error) mysqlInfra.SaleSyncResult {
		message := err.Error()
		return mysqlInfra.SaleSyncResult{Error: &message}
	}

	state, err := s.state.Find(ctx, connectionID)
	if err != nil {
		return failure(err)
	}
	if state == nil {
		return failure(errors.New("no existe el control de sincronización de la conexión"))
	}
	since := state.FloorAt
	if state.CursorAt != nil {
		since = state.CursorAt.Add(-overlap)
	}

	outcome := s.importer.run(ctx, connectionID, since, actorID)

	result := mysqlInfra.SaleSyncResult{SavedCount: outcome.saved, FailedCount: outcome.failed}
	if outcome.complete && ctx.Err() == nil {
		result.CursorAt = &startedAt
	}
	messages := outcome.messages
	if cause := context.Cause(ctx); cause != nil {
		messages = append(messages, cause.Error())
	}
	if len(messages) > 0 {
		joined := strings.Join(messages, " | ")
		result.Error = &joined
	}
	return result
}
