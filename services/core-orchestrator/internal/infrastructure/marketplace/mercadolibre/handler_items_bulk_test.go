package mercadolibre

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func bulkServer(t *testing.T, response string, requests *[]string) *ItemsHandler {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.URL.Path+"?"+r.URL.RawQuery)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(server.Close)
	return NewItemsHandler(NewClient(server.Client(), server.URL, nil))
}

func TestItemsAreReadThroughBulkAndFailedOnesSkipped(t *testing.T) {
	var requests []string
	handler := bulkServer(t, `[
		{"status_code":200,"id":"MLM1","body":{"id":"MLM1","status":"active","price":10,"available_quantity":2}},
		{"status_code":404,"id":"MLM2","body":{"error":"not_found"}}]`, &requests)
	ctx := context.Background()
	ids := []string{"MLM1", "MLM2"}

	statuses, err := handler.GetItemsStatus(ctx, "token", ids)
	if err != nil || len(statuses) != 1 || statuses[0].ID != "MLM1" || statuses[0].Status != "active" {
		t.Fatalf("statuses=%+v err=%v", statuses, err)
	}
	summaries, err := handler.GetItemsSummary(ctx, "token", ids)
	if err != nil || len(summaries) != 1 || summaries[0].Price != 10 || summaries[0].AvailableQuantity != 2 {
		t.Fatalf("summaries=%+v err=%v", summaries, err)
	}
	details, err := handler.GetItemsDetail(ctx, "token", ids)
	if err != nil || len(details) != 1 || details[0].ID != "MLM1" {
		t.Fatalf("details=%+v err=%v", details, err)
	}

	if len(requests) != 3 || requests[0] != "/items/bulk?ids=MLM1,MLM2" {
		t.Fatalf("requests = %q", requests)
	}
	if want := "/items/bulk?ids=MLM1,MLM2&attributes=body.id,body.price,body.available_quantity"; requests[1] != want {
		t.Errorf("summary request = %q, want %q", requests[1], want)
	}
	for _, field := range strings.Split(mercadoLibreItemDetailFields, ",") {
		if !strings.Contains(requests[2], "body."+field) {
			t.Errorf("detail request %q lacks body.%s", requests[2], field)
		}
	}
}

// Una respuesta con otro formato no debe parecer "no existe ninguno".
func TestItemsBulkRejectsUnexpectedShape(t *testing.T) {
	var requests []string
	handler := bulkServer(t, `[{"code":200,"body":{"id":"MLM1"}}]`, &requests)

	if _, err := handler.GetItemsStatus(context.Background(), "token", []string{"MLM1"}); err == nil {
		t.Error("status: expected an error")
	}
	if _, err := handler.GetItemsSummary(context.Background(), "token", []string{"MLM1"}); err == nil {
		t.Error("summary: expected an error")
	}
	if _, err := handler.GetItemsDetail(context.Background(), "token", []string{"MLM1"}); err == nil {
		t.Error("detail: expected an error")
	}
}
