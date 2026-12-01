package notifications

import (
	"context"
	"fmt"
	"strings"
	"time"

	"core-orchestrator/internal/domain"
)

// refreshSamplesInMessage es cuántas publicaciones con error se citan en el texto.
const refreshSamplesInMessage = 3

// refreshReportKinds: canales (ecom_channels.code) que tienen reporte propio.
var refreshReportKinds = map[string]struct{ notificationType, label string }{
	"MERCADOLIBRE": {TypeMeliRefreshFinished, "MercadoLibre"},
	"ODOO":         {TypeOdooRefreshFinished, "Odoo"},
}

// ListingRefreshFinished envía el reporte de la actualización automática de
// precio y stock de una conexión. No devuelve error: avisar nunca debe afectar
// a la sincronización.
func (s *Service) ListingRefreshFinished(ctx context.Context, result domain.ListingRefreshResult) {
	ctx, cancel := reportContext(ctx)
	defer cancel()

	logReportError("reporting listing refresh", s.reportListingRefresh(ctx, result))
}

func (s *Service) reportListingRefresh(ctx context.Context, result domain.ListingRefreshResult) error {
	connection, err := s.connections.FindByID(ctx, result.ConnectionID)
	if err != nil {
		return fmt.Errorf("loading connection %d: %w", result.ConnectionID, err)
	}
	kind, ok := refreshReportKinds[strings.ToUpper(strings.TrimSpace(connection.ChannelCode))]
	if !ok {
		return nil
	}

	n := notice{notificationType: kind.notificationType}
	var text strings.Builder
	switch {
	case result.Error != "":
		fmt.Fprintf(&text, "🔴 No se completó la actualización automática de precio y stock en %s.", kind.label)
	case len(result.Failures) > 0:
		fmt.Fprintf(&text, "🟠 Terminó con errores la actualización automática de precio y stock en %s.", kind.label)
	default:
		fmt.Fprintf(&text, "✅ Terminó la actualización automática de precio y stock en %s.", kind.label)
	}
	fmt.Fprintf(&text, "\nConexión: %s\nOrigen: %s\nDuración: %s", connection.Name, erpFeedLabel(result.Feed), formatDuration(result.Duration))

	if result.Error != "" {
		fmt.Fprintf(&text, "\n\n%s", shortError(result.Error))
	} else {
		fmt.Fprintf(&text, "\n\nPublicaciones revisadas: %d\nActualizadas: %d\nSin cambios u omitidas: %d\nCon error: %d",
			result.Total, result.Updated, result.Skipped, len(result.Failures))
	}

	rows := make([][]string, 0, len(result.Failures))
	for i, failure := range result.Failures {
		rows = append(rows, []string{failure.SKU, failure.ExternalID, sanitize(failure.Error)})
		if i < refreshSamplesInMessage {
			if i == 0 {
				text.WriteString("\n")
			}
			fmt.Fprintf(&text, "\n• %s: %s", failure.SKU, truncate(sanitize(failure.Error), 160))
		}
	}
	n.text = text.String()
	if len(rows) > refreshSamplesInMessage {
		n.attachmentName = fmt.Sprintf("errores-actualizacion-conexion-%d.csv", result.ConnectionID)
		n.attachment = buildCSV([]string{"sku", "publicacion", "error"}, rows)
	}

	// Cada corrida se reporta: la hora distingue una de otra.
	dedupeKey := fmt.Sprintf("listing_refresh:%d:%d", result.ConnectionID, s.now().UnixNano())
	return s.inUnit(ctx, func(tx unit) error {
		return s.enqueue(ctx, tx, dedupeKey, n)
	})
}

// formatDuration muestra cuánto tardó, sin fracciones de segundo.
func formatDuration(duration time.Duration) string {
	duration = duration.Round(time.Second)
	hours, minutes, seconds := int(duration.Hours()), int(duration.Minutes())%60, int(duration.Seconds())%60
	switch {
	case hours > 0:
		return fmt.Sprintf("%d h %d min", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%d min %d s", minutes, seconds)
	default:
		return fmt.Sprintf("%d s", seconds)
	}
}
