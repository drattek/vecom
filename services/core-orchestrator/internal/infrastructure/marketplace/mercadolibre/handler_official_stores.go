package mercadolibre

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
)

// OfficialStore is one entry of GET /users/{id}/brands: an Official Store the
// seller may publish under, identified by official_store_id.
type OfficialStore struct {
	ID          int64  `json:"official_store_id"`
	Name        string `json:"name"`
	FantasyName string `json:"fantasy_name"`
	Status      string `json:"status"`
	SiteID      string `json:"site_id"`
}

// GetOfficialStores calls GET /users/{userID}/brands. A seller with no Official
// Store gets an empty list, also when MercadoLibre answers 404.
func (h *UsersHandler) GetOfficialStores(ctx context.Context, accessToken string, userID int64) ([]OfficialStore, error) {
	requestURL := fmt.Sprintf("%s/users/%d/brands", h.client.baseURL, userID)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("error creating mercadolibre users/brands request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)

	response, err := h.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("error calling mercadolibre users/brands endpoint: %w", err)
	}
	defer response.Body.Close()

	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading mercadolibre users/brands response: %w", err)
	}
	if response.StatusCode == http.StatusNotFound {
		return []OfficialStore{}, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mercadolibre users/brands fetch failed: %w", parseItemAPIError(response.StatusCode, payload))
	}

	var body struct {
		Brands []OfficialStore `json:"brands"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return nil, fmt.Errorf("error decoding mercadolibre users/brands response: %w", err)
	}
	if body.Brands == nil {
		body.Brands = []OfficialStore{}
	}
	return body.Brands, nil
}

// ItemOfficialStore is an item's current Official Store; OfficialStoreID is nil
// when the item isn't in one.
type ItemOfficialStore struct {
	ID              string `json:"id"`
	OfficialStoreID *int64 `json:"official_store_id"`
}

// GetItemsOfficialStore reads the Official Store of every id through GET
// /items/bulk, keyed by item id. Ids MercadoLibre can't resolve are left out of
// the map, so "unknown" is never mistaken for "no store".
func (h *ItemsHandler) GetItemsOfficialStore(ctx context.Context, accessToken string, externalIDs []string) (map[string]ItemOfficialStore, error) {
	stores := make(map[string]ItemOfficialStore, len(externalIDs))

	for start := 0; start < len(externalIDs); start += MaxItemsBatchSize {
		end := min(start+MaxItemsBatchSize, len(externalIDs))

		entries, err := h.getItemsBulk(ctx, accessToken, externalIDs[start:end], []string{"id", "official_store_id"}, "items official store")
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.StatusCode != http.StatusOK {
				log.Printf("mercadolibre items official store: id=%s returned status_code=%d, skipping", entry.ID, entry.StatusCode)
				continue
			}
			var item ItemOfficialStore
			if err := entry.decode(&item, "items official store"); err != nil {
				return nil, err
			}
			stores[item.ID] = item
		}
	}

	return stores, nil
}

// UpdateItemOfficialStore moves an existing item to officialStoreID with PUT
// /items/{id} {"official_store_id": N}, a partial update. MercadoLibre only
// accepts stores the seller owns and may refuse the change on some listings.
func (h *ItemsHandler) UpdateItemOfficialStore(ctx context.Context, accessToken, externalID string, officialStoreID int64) error {
	payload, err := json.Marshal(map[string]int64{"official_store_id": officialStoreID})
	if err != nil {
		return fmt.Errorf("error encoding mercadolibre official store request: %w", err)
	}
	return h.putItem(ctx, accessToken, externalID, payload)
}
