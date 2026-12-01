package questions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// ErrInvalidFilter indica un filtro con un valor no admitido.
var ErrInvalidFilter = errors.New("invalid questions filter")

const (
	defaultListPageSize = 25
	maxListPageSize     = 100
	maxSearchLength     = 100
)

type ListInput struct {
	ConnectionID int64
	Status       string
	Search       string
	Offset       int
	PageSize     int
}

type ListResult struct {
	Total     int64                            `json:"total"`
	Offset    int                              `json:"offset"`
	PageSize  int                              `json:"pageSize"`
	Questions []mysqlInfra.QuestionListItemDTO `json:"questions"`
}

type QueryService struct {
	repository *mysqlInfra.QuestionsRepository
}

func NewQueryService(repository *mysqlInfra.QuestionsRepository) *QueryService {
	return &QueryService{repository: repository}
}

func (s *QueryService) List(ctx context.Context, input ListInput) (*ListResult, error) {
	filter, err := buildFilter(input)
	if err != nil {
		return nil, err
	}
	questions, total, err := s.repository.FindPaginated(ctx, filter)
	if err != nil {
		return nil, err
	}
	return &ListResult{Total: total, Offset: filter.Offset, PageSize: filter.PageSize, Questions: questions}, nil
}

func buildFilter(input ListInput) (mysqlInfra.QuestionsFilter, error) {
	filter := mysqlInfra.QuestionsFilter{
		ConnectionID: input.ConnectionID,
		Status:       input.Status,
		Search:       strings.TrimSpace(input.Search),
		Offset:       max(input.Offset, 0),
		PageSize:     input.PageSize,
	}
	if filter.PageSize <= 0 {
		filter.PageSize = defaultListPageSize
	}
	filter.PageSize = min(filter.PageSize, maxListPageSize)
	if len([]rune(filter.Search)) > maxSearchLength {
		return filter, fmt.Errorf("%w: la búsqueda es demasiado larga", ErrInvalidFilter)
	}
	if filter.Status != "" && !slices.Contains(knownStatuses, filter.Status) {
		return filter, fmt.Errorf("%w: status", ErrInvalidFilter)
	}
	return filter, nil
}
