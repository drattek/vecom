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
	service *stockHoldsApp.Service
}

func NewStockHoldsHandler(service *stockHoldsApp.Service) *StockHoldsHandler {
	return &StockHoldsHandler{service: service}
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
		if errors.Is(err, mysqlInfra.ErrStockHoldsSchemaMissing) {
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
