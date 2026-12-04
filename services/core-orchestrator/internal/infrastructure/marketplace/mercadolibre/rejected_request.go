package mercadolibre

// RejectedRequestError keeps exactly what was sent and what MercadoLibre
// answered when it rejects a request, so both can be handed to its support
// team. The payload never holds the access token, which travels in a header.
type RejectedRequestError struct {
	Method     string
	URL        string
	StatusCode int
	Request    []byte
	Response   []byte
	Err        error
}

func (e *RejectedRequestError) Error() string { return e.Err.Error() }
func (e *RejectedRequestError) Unwrap() error { return e.Err }

// RejectedRequest exposes the exchange without callers depending on this type.
func (e *RejectedRequestError) RejectedRequest() (method, url string, statusCode int, request, response string) {
	return e.Method, e.URL, e.StatusCode, string(e.Request), string(e.Response)
}
