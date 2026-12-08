package http

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	stockHoldsApp "core-orchestrator/internal/application/stock_holds"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// StockHoldsHandler expone el stock apartado por ventas sin entregar (ADR 0014).
type StockHoldsHandler struct {
	service   *stockHoldsApp.Service
	publisher *stockHoldsApp.Publisher
}

func NewStockHoldsHandler(service *stockHoldsApp.Service, publisher *stockHoldsApp.Publisher) *StockHoldsHandler {
	return &StockHoldsHandler{service: service, publisher: publisher}
}

// PushStatus: GET /api/sales/stock-holds/push
func (h *StockHoldsHandler) PushStatus(w http.ResponseWriter, r *http.Request) {
	status, err := h.publisher.Status(r.Context())
	writeStockHolds(w, status, err)
}

// SetPush: PUT /api/sales/stock-holds/push {"enabled": bool}. Solo admin.
func (h *StockHoldsHandler) SetPush(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "sesión no válida")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "enabled es obligatorio")
		return
	}
	// Activar sin las columnas de la fase de cálculo dejaría todos los envíos
	// fallando.
	if *body.Enabled {
		if _, err := h.service.Report(r.Context()); err != nil {
			writeStockHolds(w, nil, err)
			return
		}
	}
	if err := h.publisher.SetEnabled(r.Context(), *body.Enabled, user.ID); err != nil {
		writeStockHolds(w, nil, err)
		return
	}
	h.PushStatus(w, r)
}

// Report: GET /api/sales/stock-holds
func (h *StockHoldsHandler) Report(w http.ResponseWriter, r *http.Request) {
	report, err := h.service.Report(r.Context())
	writeStockHolds(w, report, err)
}

// ForProduct: GET /api/products/{productId}/details/inventory/holds
func (h *StockHoldsHandler) ForProduct(w http.ResponseWriter, r *http.Request) {
	productID, err := strconv.ParseInt(chi.URLParam(r, "productId"), 10, 64)
	if err != nil || productID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "productId inválido")
		return
	}
	holds, err := h.service.ForProduct(r.Context(), productID)
	writeStockHolds(w, holds, err)
}

func writeStockHolds(w http.ResponseWriter, payload any, err error) {
	if err != nil {
		if errors.Is(err, mysqlInfra.ErrStockHoldsSchemaMissing) || errors.Is(err, mysqlInfra.ErrStockHoldPushSchemaMissing) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		log.Printf("stock holds: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "no se pudo calcular el stock apartado")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("stock holds: encoding response: %v", err)
	}
}
