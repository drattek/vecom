package questions

import (
	"context"
	"errors"
	"fmt"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	// Una pregunta pide respuesta pronto: el mínimo es menor que el de ventas.
	minInterval     = 5 * time.Minute
	maxInterval     = 24 * time.Hour
	defaultInterval = 15 * time.Minute
)

var ErrInvalidSyncInterval = errors.New("el intervalo debe estar entre 5 minutos y 24 horas")

type settingsStore interface {
	Find(ctx context.Context) (*mysqlInfra.SaleSyncSettingsDTO, error)
	Save(ctx context.Context, settings mysqlInfra.SaleSyncSettingsDTO, actorID int64) error
}

// Settings es la configuración vigente de las corridas periódicas.
type Settings struct {
	Enabled  bool
	Interval time.Duration
}

// Settings: mientras no se guarde nada desde el dashboard, la sincronización
// automática está apagada.
func (s *SyncService) Settings(ctx context.Context) (Settings, error) {
	saved, err := s.settings.Find(ctx)
	if err != nil {
		return Settings{}, err
	}
	if saved == nil {
		return Settings{Interval: defaultInterval}, nil
	}
	interval := time.Duration(saved.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = defaultInterval
	}
	return Settings{Enabled: saved.IsEnabled, Interval: interval}, nil
}

// UpdateSettings guarda la configuración; se aplica en la siguiente revisión,
// sin reiniciar el servicio.
func (s *SyncService) UpdateSettings(ctx context.Context, enabled bool, interval time.Duration, actorID int64) (Settings, error) {
	if interval < minInterval || interval > maxInterval {
		return Settings{}, ErrInvalidSyncInterval
	}
	if err := s.settings.Save(ctx, mysqlInfra.SaleSyncSettingsDTO{
		IsEnabled: enabled, IntervalMinutes: int(interval.Minutes()),
	}, actorID); err != nil {
		return Settings{}, err
	}
	return s.Settings(ctx)
}

// describe es el texto del log al cambiar la configuración vigente.
func (c Settings) describe() string {
	if !c.Enabled {
		return "questions sync: ejecución periódica apagada; solo manual"
	}
	return fmt.Sprintf("questions sync: activo, cada %s", c.Interval)
}
