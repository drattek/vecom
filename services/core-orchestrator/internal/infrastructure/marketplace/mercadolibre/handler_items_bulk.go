package mercadolibre

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// bulkItemEntry is one element of GET /items/bulk. StatusCode and ID are per
// item; Body is only meaningful when StatusCode is 200.
type bulkItemEntry struct {
	StatusCode int             `json:"status_code"`
	ID         string          `json:"id"`
	Body       json.RawMessage `json:"body"`
}

// getItemsBulk calls GET /items/bulk for at most MaxItemsBatchSize ids. It
// replaces the GET /items?ids= multiget, which MercadoLibre rejects with 403
// ResourceDeprecated. fields restricts what each body carries (all of it when
// empty). what names the caller in error messages.
//
// An entry without status_code is an error rather than a skipped item: an
// unexpected response shape must not pass for "none of these items exist".
func (h *ItemsHandler) getItemsBulk(ctx context.Context, accessToken string, externalIDs, fields []string, what string) ([]bulkItemEntry, error) {
	requestURL := fmt.Sprintf("%s/items/bulk?ids=%s", h.client.baseURL, strings.Join(externalIDs, ","))
	if len(fields) > 0 {
		// /items/bulk selects fields through their path inside each element.
		requestURL += "&attributes=body." + strings.Join(fields, ",body.")
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("error creating mercadolibre %s request: %w", what, err)
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)

	response, err := h.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("error calling mercadolibre %s endpoint: %w", what, err)
	}
	defer response.Body.Close()

	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading mercadolibre %s response: %w", what, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mercadolibre %s failed (%d): %s", what, response.StatusCode, payload)
	}

	var entries []bulkItemEntry
	if err := json.Unmarshal(payload, &entries); err != nil {
		return nil, fmt.Errorf("error decoding mercadolibre %s response: %w", what, err)
	}
	for _, entry := range entries {
		if entry.StatusCode == 0 {
			return nil, fmt.Errorf("unexpected mercadolibre %s response: an item has no status_code", what)
		}
	}
	return entries, nil
}

// decode reads the entry's body into target.
func (e bulkItemEntry) decode(target any, what string) error {
	if err := json.Unmarshal(e.Body, target); err != nil {
		return fmt.Errorf("error decoding mercadolibre %s of item %s: %w", what, e.ID, err)
	}
	return nil
}
