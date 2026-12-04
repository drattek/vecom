package mercadolibre

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// El rechazo de POST /items conserva el JSON enviado y la respuesta tal cual,
// sin el access token.
func TestCreateItemKeepsRejectedExchange(t *testing.T) {
	const response = `{"message":"body.required_fields","status":400}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "abc-123")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()

	handler := NewItemsHandler(NewClient(server.Client(), server.URL, nil))
	_, err := handler.CreateItem(context.Background(), CreateItemRequest{
		AccessToken: "secreto",
		Vals:        CreateItemVals{FamilyName: "Tolva"},
	})

	var rejected *RejectedRequestError
	if !errors.As(err, &rejected) {
		t.Fatalf("esperaba RejectedRequestError, obtuve %v", err)
	}
	method, url, status, request, got := rejected.RejectedRequest()
	if method != http.MethodPost || url != server.URL+"/items" || status != http.StatusBadRequest || got != response {
		t.Errorf("%s %s %d %s", method, url, status, got)
	}
	if requestID, occurredAt := rejected.RequestTrace(); requestID != "abc-123" || occurredAt.IsZero() {
		t.Errorf("requestID = %q, occurredAt = %v", requestID, occurredAt)
	}
	if !strings.Contains(request, `"family_name":"Tolva"`) || strings.Contains(request, "secreto") {
		t.Errorf("request = %s", request)
	}
}
