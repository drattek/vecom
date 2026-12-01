package questions

import (
	"context"
	"errors"
	"fmt"

	mercadoLibreInfra "core-orchestrator/internal/infrastructure/marketplace/mercadolibre"
)

// TokenEnsurer entrega un access token vigente de la conexión.
type TokenEnsurer interface {
	EnsureValidAccessToken(ctx context.Context, connectionID int64) (string, error)
}

// MercadoLibreAPI implementa MarketplaceAPI con los clientes de MercadoLibre.
type MercadoLibreAPI struct {
	questions *mercadoLibreInfra.QuestionsHandler
	items     *mercadoLibreInfra.ItemsHandler
	users     *mercadoLibreInfra.UsersHandler
	tokens    TokenEnsurer
}

func NewMercadoLibreAPI(
	questions *mercadoLibreInfra.QuestionsHandler,
	items *mercadoLibreInfra.ItemsHandler,
	users *mercadoLibreInfra.UsersHandler,
	tokens TokenEnsurer,
) *MercadoLibreAPI {
	return &MercadoLibreAPI{questions: questions, items: items, users: users, tokens: tokens}
}

func (a *MercadoLibreAPI) token(ctx context.Context, connectionID int64) (string, error) {
	token, err := a.tokens.EnsureValidAccessToken(ctx, connectionID)
	if err != nil {
		return "", fmt.Errorf("obteniendo el access token: %w", err)
	}
	return token, nil
}

func (a *MercadoLibreAPI) SellerID(ctx context.Context, connectionID int64) (int64, error) {
	token, err := a.token(ctx, connectionID)
	if err != nil {
		return 0, err
	}
	me, err := a.users.GetMe(ctx, token)
	if err != nil {
		return 0, fmt.Errorf("identificando al vendedor: %w", err)
	}
	if me.ID <= 0 {
		return 0, errors.New("MercadoLibre no devolvió el id del vendedor")
	}
	return me.ID, nil
}

func (a *MercadoLibreAPI) Search(ctx context.Context, connectionID int64, params mercadoLibreInfra.SearchQuestionsParams) (*mercadoLibreInfra.QuestionsPage, error) {
	token, err := a.token(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return a.questions.Search(ctx, token, params)
}

func (a *MercadoLibreAPI) Question(ctx context.Context, connectionID int64, questionID string) (*mercadoLibreInfra.Question, error) {
	token, err := a.token(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return a.questions.Get(ctx, token, questionID)
}

func (a *MercadoLibreAPI) Items(ctx context.Context, connectionID int64, itemIDs []string) ([]mercadoLibreInfra.ItemBrief, error) {
	token, err := a.token(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return a.items.GetItemsBrief(ctx, token, itemIDs)
}
