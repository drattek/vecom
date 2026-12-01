package http

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	questionsApp "core-orchestrator/internal/application/questions"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// QuestionsHandler expone "Ventas → Preguntas" (ADR 0013).
type QuestionsHandler struct {
	queries *questionsApp.QueryService
	sync    *questionsApp.SyncService
}

func NewQuestionsHandler(queries *questionsApp.QueryService, syncService *questionsApp.SyncService) *QuestionsHandler {
	return &QuestionsHandler{queries: queries, sync: syncService}
}

// List: GET /api/questions
func (h *QuestionsHandler) List(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	connectionID := int64(0)
	if raw := query.Get("connectionId"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			writeJSONError(w, http.StatusBadRequest, "connectionId inválido")
			return
		}
		connectionID = parsed
	}
	offset, _ := strconv.Atoi(query.Get("offset"))
	pageSize, _ := strconv.Atoi(query.Get("pageSize"))

	result, err := h.queries.List(r.Context(), questionsApp.ListInput{
		ConnectionID: connectionID,
		Status:       query.Get("status"),
		Search:       query.Get("search"),
		Offset:       offset,
		PageSize:     pageSize,
	})
	if err != nil {
		if errors.Is(err, questionsApp.ErrInvalidFilter) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		log.Printf("error listing questions: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "no se pudieron consultar las preguntas")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// SyncStatus: GET /api/questions/sync-status
func (h *QuestionsHandler) SyncStatus(w http.ResponseWriter, r *http.Request) {
	connections, err := h.sync.Status(r.Context())
	if err != nil {
		log.Printf("error reading questions sync status: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "no se pudo consultar el estado de la sincronización")
		return
	}
	settings, err := h.sync.Settings(r.Context())
	if err != nil {
		log.Printf("error reading questions sync settings: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "no se pudo consultar el estado de la sincronización")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":         settings.Enabled,
		"intervalMinutes": int(settings.Interval.Minutes()),
		"connections":     connections,
	})
}

// UpdateSyncSettings: PUT /api/questions/sync-settings (solo admin) activa o
// apaga la sincronización periódica y fija cada cuánto corre.
func (h *QuestionsHandler) UpdateSyncSettings(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var request struct {
		Enabled         *bool `json:"enabled"`
		IntervalMinutes int   `json:"intervalMinutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "cuerpo de la petición inválido")
		return
	}

	settings, err := h.sync.UpdateSettings(r.Context(), *request.Enabled,
		time.Duration(request.IntervalMinutes)*time.Minute, user.ID)
	switch {
	case errors.Is(err, questionsApp.ErrInvalidSyncInterval):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, mysqlInfra.ErrSaleSyncSettingsTableMissing):
		writeJSONError(w, http.StatusConflict, "Falta ejecutar 2026-12-01_marketplace_questions.sql en la base de datos.")
	case err != nil:
		log.Printf("error saving questions sync settings: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "no se pudo guardar la configuración")
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":         settings.Enabled,
			"intervalMinutes": int(settings.Interval.Minutes()),
		})
	}
}

// Sync: POST /api/questions/sync con {"connectionId": N}; sin connectionId
// sincroniza todas las conexiones activas.
func (h *QuestionsHandler) Sync(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ConnectionID int64 `json:"connectionId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "cuerpo de la petición inválido")
		return
	}
	if request.ConnectionID < 0 {
		writeJSONError(w, http.StatusBadRequest, "connectionId inválido")
		return
	}

	var actorID *int64
	if user, ok := UserFromContext(r.Context()); ok {
		id := int64(user.ID)
		actorID = &id
	}

	queued, err := h.sync.Request(r.Context(), request.ConnectionID, actorID)
	switch {
	case errors.Is(err, questionsApp.ErrConnectionNotSyncable):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, questionsApp.ErrSyncAlreadyRunning):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, questionsApp.ErrSyncQueueFull):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		log.Printf("error requesting questions sync: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "no se pudo iniciar la sincronización")
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"connectionIds": queued})
	}
}
