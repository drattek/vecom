package mercadolibre

import "time"

// RejectedRequestError keeps exactly what was sent and what MercadoLibre
// answered when it rejects a request, so both can be handed to its support
// team. The payload never holds the access token, which travels in a header.
type RejectedRequestError struct {
	Method     string
	URL        string
	StatusCode int
	Request    []byte
	Response   []byte
	// RequestID is the response's X-Request-Id header (empty if absent), which
	// support uses to find the call in MercadoLibre's logs.
	RequestID  string
	OccurredAt time.Time
	Err        error
}

func (e *RejectedRequestError) Error() string { return e.Err.Error() }
func (e *RejectedRequestError) Unwrap() error { return e.Err }

// RequestTrace identifies when the rejected call happened and under which id.
func (e *RejectedRequestError) RequestTrace() (requestID string, occurredAt time.Time) {
	return e.RequestID, e.OccurredAt
}

// RejectedRequest exposes the exchange without callers depending on this type.
func (e *RejectedRequestError) RejectedRequest() (method, url string, statusCode int, request, response string) {
	return e.Method, e.URL, e.StatusCode, string(e.Request), string(e.Response)
}
