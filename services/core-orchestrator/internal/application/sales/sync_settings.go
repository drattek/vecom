package sales

import (
	"context"
	"errors"
	"fmt"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	minInterval = 15 * time.Minute
	maxInterval = 24 * time.Hour
)

var ErrInvalidSyncInterval = errors.New("el intervalo debe estar entre 15 minutos y 24 horas")

// Origen de la configuración vigente.
const (
	SettingsFromDashboard   = "dashboard"
	SettingsFromEnvironment = "environment"
)

type settingsStore interface {
	Find(ctx context.Context) (*mysqlInfra.SaleSyncSettingsDTO, error)
	Save(ctx context.Context, settings mysqlInfra.SaleSyncSettingsDTO, actorID int64) error
}

// Settings es la configuración vigente de las corridas periódicas.
type Settings struct {
	Enabled  bool
	Interval time.Duration
	Source   string
}

// Settings: lo guardado desde el dashboard manda; mientras no haya nada, las
// variables de entorno.
func (s *SyncService) Settings(ctx context.Context) (Settings, error) {
	saved, err := s.settings.Find(ctx)
	if err != nil {
		return Settings{}, err
	}
	if saved == nil {
		return Settings{Enabled: s.config.Enabled, Interval: s.config.Interval, Source: SettingsFromEnvironment}, nil
	}
	interval := time.Duration(saved.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = s.config.Interval
	}
	return Settings{Enabled: saved.IsEnabled, Interval: interval, Source: SettingsFromDashboard}, nil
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
	source := "variables de entorno"
	if c.Source == SettingsFromDashboard {
		source = "configuración del dashboard"
	}
	if !c.Enabled {
		return fmt.Sprintf("sales sync: ejecución periódica apagada (%s); solo manual", source)
	}
	return fmt.Sprintf("sales sync: activo, cada %s (%s)", c.Interval, source)
}
