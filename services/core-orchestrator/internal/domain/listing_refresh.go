package domain

import "time"

// ListingRefreshFailure es una publicación que no se pudo actualizar.
type ListingRefreshFailure struct {
	SKU        string
	ExternalID string
	Error      string
}

// ListingRefreshResult es el saldo de la actualización automática de precio y
// stock de una conexión, que corre al terminar una sincronización del ERP.
type ListingRefreshResult struct {
	ConnectionID int64
	// Feed es la sincronización del ERP que la disparó (ErpFeed*).
	Feed     string
	Total    int
	Updated  int
	Skipped  int
	Failures []ListingRefreshFailure
	Duration time.Duration
	// Error no vacío: la actualización no se pudo completar.
	Error string
}
