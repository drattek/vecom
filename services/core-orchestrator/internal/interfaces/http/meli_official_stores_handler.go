package http

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	officialStoresApp "core-orchestrator/internal/application/meli_official_stores"
)

type MeliOfficialStoresHandler struct {
	service *officialStoresApp.Service
}

func NewMeliOfficialStoresHandler(service *officialStoresApp.Service) *MeliOfficialStoresHandler {
	return &MeliOfficialStoresHandler{service: service}
}

// ListStores returns the Official Stores of the connection's account.
func (h *MeliOfficialStoresHandler) ListStores(w http.ResponseWriter, r *http.Request) {
	connectionID, ok := officialStoresConnectionID(w, r)
	if !ok {
		return
	}
	stores, err := h.service.Stores(r.Context(), connectionID)
	if err != nil {
		writeOfficialStoresError(w, connectionID, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"stores": stores})
}

// ListingStores reports the current Official Store of the listings given in
// ?listingIds=1,2,3.
func (h *MeliOfficialStoresHandler) ListingStores(w http.ResponseWriter, r *http.Request) {
	connectionID, ok := officialStoresConnectionID(w, r)
	if !ok {
		return
	}
	var listingIDs []int64
	for _, raw := range strings.Split(r.URL.Query().Get("listingIds"), ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "listingIds inválido")
			return
		}
		listingIDs = append(listingIDs, id)
	}
	listings, err := h.service.ListingStores(r.Context(), connectionID, listingIDs)
	if err != nil {
		writeOfficialStoresError(w, connectionID, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"listings": listings})
}

// ReadStatus reports how many publications of the connection still have no
// stored Official Store.
func (h *MeliOfficialStoresHandler) ReadStatus(w http.ResponseWriter, r *http.Request) {
	connectionID, ok := officialStoresConnectionID(w, r)
	if !ok {
		return
	}
	status, err := h.service.ReadStatus(r.Context(), connectionID)
	if err != nil {
		writeOfficialStoresError(w, connectionID, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

type readOfficialStoresRequest struct {
	AfterID    int64 `json:"afterId"`
	OnlyUnread bool  `json:"onlyUnread"`
}

// ReadBatch reads from MercadoLibre and stores the Official Store of the next
// batch of publications; the caller repeats with nextAfterId until done.
func (h *MeliOfficialStoresHandler) ReadBatch(w http.ResponseWriter, r *http.Request) {
	connectionID, ok := officialStoresConnectionID(w, r)
	if !ok {
		return
	}
	var req readOfficialStoresRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	result, err := h.service.ReadBatch(r.Context(), connectionID, req.AfterID, req.OnlyUnread)
	if err != nil {
		writeOfficialStoresError(w, connectionID, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

type assignOfficialStoreRequest struct {
	OfficialStoreID int64   `json:"officialStoreId"`
	ListingIDs      []int64 `json:"listingIds"`
}

// Assign moves a batch of listings into an Official Store and reports the result
// of each one.
func (h *MeliOfficialStoresHandler) Assign(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	connectionID, ok := officialStoresConnectionID(w, r)
	if !ok {
		return
	}
	var req assignOfficialStoreRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	result, err := h.service.Assign(r.Context(), officialStoresApp.AssignInput{
		ConnectionID:    connectionID,
		OfficialStoreID: req.OfficialStoreID,
		ListingIDs:      req.ListingIDs,
		ActorID:         user.ID,
	})
	if err != nil {
		writeOfficialStoresError(w, connectionID, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func officialStoresConnectionID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid connection id")
		return 0, false
	}
	return id, true
}

func writeOfficialStoresError(w http.ResponseWriter, connectionID int64, err error) {
	switch {
	case errors.Is(err, officialStoresApp.ErrInvalidConnection),
		errors.Is(err, officialStoresApp.ErrNotMercadoLibre),
		errors.Is(err, officialStoresApp.ErrInvalidListings),
		errors.Is(err, officialStoresApp.ErrUnknownStore):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("meli official stores (connection %d): %v", connectionID, err)
		// 500 y no 502: un proxy intermedio puede reemplazar el cuerpo de un 502
		// por su propia página y ocultar la causa en la pantalla.
		writeJSONError(w, http.StatusInternalServerError, "no se pudo completar la operación de tiendas oficiales: "+err.Error())
	}
}
