package mercadolibre

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// QuestionsHandler consulta las preguntas recibidas por el vendedor (ADR 0013).
// Solo lectura.
type QuestionsHandler struct {
	// api reutiliza el GET autenticado y sus errores (SalesAPIError).
	api *SalesHandler
}

func NewQuestionsHandler(client *Client) *QuestionsHandler {
	return &QuestionsHandler{api: NewSalesHandler(client)}
}

// Question es una pregunta con api_version=4. No se decodifican los datos del
// comprador.
type Question struct {
	ID          FlexString `json:"id"`
	ItemID      FlexString `json:"item_id"`
	Status      string     `json:"status"`
	Text        string     `json:"text"`
	DateCreated string     `json:"date_created"`
	Answer      *struct {
		Text        string `json:"text"`
		DateCreated string `json:"date_created"`
	} `json:"answer"`
}

type SearchQuestionsParams struct {
	SellerID int64
	// Status vacío trae todas.
	Status string
	Offset int
	Limit  int
}

type QuestionsPage struct {
	Total     int        `json:"total"`
	Questions []Question `json:"questions"`
}

// Search devuelve las preguntas del vendedor, de la más nueva a la más antigua.
func (h *QuestionsHandler) Search(ctx context.Context, accessToken string, params SearchQuestionsParams) (*QuestionsPage, error) {
	query := url.Values{}
	query.Set("seller_id", strconv.FormatInt(params.SellerID, 10))
	query.Set("api_version", "4")
	query.Set("sort_fields", "date_created")
	query.Set("sort_types", "DESC")
	query.Set("offset", strconv.Itoa(params.Offset))
	query.Set("limit", strconv.Itoa(params.Limit))
	if params.Status != "" {
		query.Set("status", params.Status)
	}

	body, err := h.api.get(ctx, accessToken, "questions/search", "/questions/search?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var page QuestionsPage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("error decoding mercadolibre questions: %w", err)
	}
	return &page, nil
}

func (h *QuestionsHandler) Get(ctx context.Context, accessToken, questionID string) (*Question, error) {
	body, err := h.api.get(ctx, accessToken, "questions/"+questionID,
		"/questions/"+url.PathEscape(questionID)+"?api_version=4", nil)
	if err != nil {
		return nil, err
	}
	var question Question
	if err := json.Unmarshal(body, &question); err != nil {
		return nil, fmt.Errorf("error decoding mercadolibre question %s: %w", questionID, err)
	}
	return &question, nil
}

// ItemBrief son los datos de una publicación que acompañan a una pregunta.
type ItemBrief struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Permalink string `json:"permalink"`
}

// GetItemsBrief consulta hasta MaxItemsBatchSize publicaciones. Las que
// MercadoLibre no resuelve se omiten.
func (h *ItemsHandler) GetItemsBrief(ctx context.Context, accessToken string, externalIDs []string) ([]ItemBrief, error) {
	if len(externalIDs) == 0 {
		return nil, nil
	}
	entries, err := h.getItemsBulk(ctx, accessToken, externalIDs, []string{"id", "title", "permalink"}, "item brief")
	if err != nil {
		return nil, err
	}
	items := make([]ItemBrief, 0, len(entries))
	for _, entry := range entries {
		if entry.StatusCode != http.StatusOK {
			continue
		}
		var item ItemBrief
		if err := entry.decode(&item, "item brief"); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}
