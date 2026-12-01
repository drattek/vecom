package questions

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	mercadoLibreInfra "core-orchestrator/internal/infrastructure/marketplace/mercadolibre"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

// Estados de una pregunta.
const (
	StatusUnanswered       = "unanswered"
	StatusAnswered         = "answered"
	StatusClosedUnanswered = "closed_unanswered"
	StatusUnderReview      = "under_review"
	StatusBanned           = "banned"
	StatusDeleted          = "deleted"
	StatusDisabled         = "disabled"
	StatusUnknown          = "unknown"
)

var knownStatuses = []string{
	StatusUnanswered, StatusAnswered, StatusClosedUnanswered, StatusUnderReview,
	StatusBanned, StatusDeleted, StatusDisabled, StatusUnknown,
}

const (
	pageSize = 50
	// externalUnanswered es el filtro de MercadoLibre para las pendientes.
	externalUnanswered = "UNANSWERED"
	// maxConsecutiveFailures detiene una corrida cuando todo está fallando.
	maxConsecutiveFailures = 10
)

var errTooManyFailures = errors.New("demasiados fallos seguidos, la corrida se detuvo")

// MarketplaceAPI son las consultas que necesita el importador. El token se
// pide en cada consulta: una carga larga puede sobrevivir al token.
type MarketplaceAPI interface {
	// SellerID identifica al vendedor de la conexión.
	SellerID(ctx context.Context, connectionID int64) (int64, error)
	Search(ctx context.Context, connectionID int64, params mercadoLibreInfra.SearchQuestionsParams) (*mercadoLibreInfra.QuestionsPage, error)
	Question(ctx context.Context, connectionID int64, questionID string) (*mercadoLibreInfra.Question, error)
	// Items admite como máximo mercadoLibreInfra.MaxItemsBatchSize ids.
	Items(ctx context.Context, connectionID int64, itemIDs []string) ([]mercadoLibreInfra.ItemBrief, error)
}

type questionStore interface {
	Save(ctx context.Context, record mysqlInfra.QuestionRecord, actorID *int64, now time.Time) error
	FindPendingExternalIDs(ctx context.Context, connectionID int64) ([]string, error)
	FindKnownItems(ctx context.Context, connectionID int64, itemIDs []string) (map[string]mysqlInfra.QuestionItemDTO, error)
	MarkDeleted(ctx context.Context, connectionID int64, externalID string, actorID *int64, now time.Time) error
}

type productFinder interface {
	FindProductIDByListing(ctx context.Context, connectionID int64, listingExternalID string) (*int64, error)
}

type importer struct {
	store    questionStore
	products productFinder
	api      MarketplaceAPI
	now      func() time.Time
}

type importOutcome struct {
	saved  int
	failed int
	// complete: se recorrieron las búsquedas y se guardó todo lo encontrado.
	complete bool
	messages []string
}

// collection junta las preguntas de las búsquedas sin repetirlas.
type collection struct {
	seen    map[string]bool
	records []mysqlInfra.QuestionRecord
}

func (c *collection) add(connectionID int64, question mercadoLibreInfra.Question) error {
	if c.seen[string(question.ID)] {
		return nil
	}
	record, err := mapQuestion(connectionID, question)
	if err != nil {
		return err
	}
	c.seen[record.ExternalID] = true
	c.records = append(c.records, record)
	return nil
}

// run trae (1) todas las pendientes, (2) las hechas desde since, aunque ya
// estén atendidas, y (3) las guardadas como pendientes que no aparecieron en
// (1) ni (2), porque cambiaron de estado.
func (i *importer) run(ctx context.Context, connectionID int64, since time.Time, actorID *int64) importOutcome {
	var outcome importOutcome

	sellerID, err := i.api.SellerID(ctx, connectionID)
	if err != nil {
		outcome.messages = append(outcome.messages, "no se pudo abrir la conexión: "+err.Error())
		return outcome
	}

	found := &collection{seen: make(map[string]bool)}
	var invalid []error
	searchErr := i.search(ctx, connectionID, sellerID, externalUnanswered, time.Time{}, found, &invalid)
	if searchErr == nil {
		searchErr = i.search(ctx, connectionID, sellerID, "", since, found, &invalid)
	}
	if searchErr != nil {
		outcome.messages = append(outcome.messages, searchErr.Error())
	}

	var pendingErr error
	if searchErr == nil {
		pendingErr = i.refreshPending(ctx, connectionID, actorID, found, &invalid)
	}

	if warning := i.describeItems(ctx, connectionID, found.records); warning != "" {
		outcome.messages = append(outcome.messages, warning)
	}

	saveFailures, saveErr := i.save(ctx, connectionID, found.records, actorID, &outcome)

	outcome.failed = len(invalid) + saveFailures
	if pendingErr != nil {
		outcome.messages = append(outcome.messages, "preguntas pendientes: "+pendingErr.Error())
	}
	if len(invalid) > 0 {
		outcome.messages = append(outcome.messages, fmt.Sprintf("%d pregunta(s) con datos inválidos. Primer error: %v", len(invalid), invalid[0]))
	}
	if saveErr != nil {
		outcome.messages = append(outcome.messages, fmt.Sprintf("%d pregunta(s) no se pudieron guardar. Primer error: %v", saveFailures, saveErr))
	}
	// Un fallo al refrescar una pendiente no frena el cursor: se reintenta
	// igual en la siguiente corrida.
	outcome.complete = searchErr == nil && saveFailures == 0 && len(invalid) == 0
	return outcome
}

// search recorre las páginas, de la más nueva a la más antigua. Con since se
// detiene al llegar a una pregunta anterior.
func (i *importer) search(ctx context.Context, connectionID, sellerID int64, status string, since time.Time, found *collection, invalid *[]error) error {
	for offset := 0; ; {
		page, err := i.api.Search(ctx, connectionID, mercadoLibreInfra.SearchQuestionsParams{
			SellerID: sellerID, Status: status, Offset: offset, Limit: pageSize,
		})
		if err != nil {
			return fmt.Errorf("buscando preguntas (offset %d): %w", offset, err)
		}
		for _, question := range page.Questions {
			if asked := parseTime(question.DateCreated); !since.IsZero() && asked != nil && asked.Before(since) {
				return nil
			}
			if err := found.add(connectionID, question); err != nil {
				*invalid = append(*invalid, err)
			}
		}
		offset += len(page.Questions)
		if len(page.Questions) == 0 || offset >= page.Total {
			return nil
		}
	}
}

func (i *importer) refreshPending(ctx context.Context, connectionID int64, actorID *int64, found *collection, invalid *[]error) error {
	pending, err := i.store.FindPendingExternalIDs(ctx, connectionID)
	if err != nil {
		return err
	}
	consecutive := 0
	var firstErr error
	for _, id := range pending {
		if found.seen[id] {
			continue
		}
		question, err := i.api.Question(ctx, connectionID, id)
		switch {
		case mercadoLibreInfra.IsSalesNotFound(err):
			err = i.store.MarkDeleted(ctx, connectionID, id, actorID, i.now())
		case err == nil:
			if addErr := found.add(connectionID, *question); addErr != nil {
				*invalid = append(*invalid, addErr)
			}
		}
		if err == nil {
			consecutive = 0
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		log.Printf("questions sync: pregunta %s: %v", id, err)
		if firstErr == nil {
			firstErr = fmt.Errorf("pregunta %s: %w", id, err)
		}
		if consecutive++; consecutive >= maxConsecutiveFailures {
			return errors.Join(errTooManyFailures, firstErr)
		}
	}
	return firstErr
}

// describeItems completa el título y el enlace de cada publicación: primero
// con lo ya guardado y el resto desde MercadoLibre. Un fallo no impide guardar
// las preguntas; devuelve el aviso.
func (i *importer) describeItems(ctx context.Context, connectionID int64, records []mysqlInfra.QuestionRecord) string {
	itemIDs := make([]string, 0, len(records))
	for _, record := range records {
		if !slices.Contains(itemIDs, record.ItemExternalID) {
			itemIDs = append(itemIDs, record.ItemExternalID)
		}
	}
	if len(itemIDs) == 0 {
		return ""
	}

	items, err := i.store.FindKnownItems(ctx, connectionID, itemIDs)
	if err != nil {
		return "títulos de publicaciones: " + err.Error()
	}
	missing := slices.DeleteFunc(slices.Clone(itemIDs), func(id string) bool {
		_, known := items[id]
		return known
	})

	warning := ""
	for batch := range slices.Chunk(missing, mercadoLibreInfra.MaxItemsBatchSize) {
		briefs, err := i.api.Items(ctx, connectionID, batch)
		if err != nil {
			warning = "títulos de publicaciones: " + err.Error()
			break
		}
		for _, brief := range briefs {
			if brief.Title == "" {
				continue
			}
			items[brief.ID] = mysqlInfra.QuestionItemDTO{Title: brief.Title, Permalink: optional(brief.Permalink)}
		}
	}

	for index := range records {
		if item, ok := items[records[index].ItemExternalID]; ok {
			records[index].ItemTitle = optional(item.Title)
			records[index].ItemPermalink = item.Permalink
		}
	}
	return warning
}

// save vincula cada pregunta con el catálogo por su publicación y la guarda.
// Devuelve cuántas fallaron y el primer error.
func (i *importer) save(ctx context.Context, connectionID int64, records []mysqlInfra.QuestionRecord, actorID *int64, outcome *importOutcome) (int, error) {
	failed, consecutive := 0, 0
	var firstErr error
	products := make(map[string]*int64)
	for index, record := range records {
		err := ctx.Err()
		if err == nil {
			productID, cached := products[record.ItemExternalID]
			if !cached {
				if productID, err = i.products.FindProductIDByListing(ctx, connectionID, record.ItemExternalID); err == nil {
					products[record.ItemExternalID] = productID
				}
			}
			if err == nil {
				record.ProductID = productID
				err = i.store.Save(ctx, record, actorID, i.now())
			}
		}
		if err == nil {
			outcome.saved++
			consecutive = 0
			continue
		}
		failed++
		consecutive++
		if firstErr == nil {
			firstErr = fmt.Errorf("pregunta %s: %w", record.ExternalID, err)
		}
		if ctx.Err() != nil || consecutive >= maxConsecutiveFailures {
			return failed + len(records) - index - 1, firstErr
		}
	}
	return failed, firstErr
}

func mapQuestion(connectionID int64, question mercadoLibreInfra.Question) (mysqlInfra.QuestionRecord, error) {
	id, itemID := string(question.ID), string(question.ItemID)
	askedAt := parseTime(question.DateCreated)
	if id == "" || itemID == "" || askedAt == nil {
		// Sin el texto: lo escribió un comprador.
		return mysqlInfra.QuestionRecord{}, fmt.Errorf("pregunta %q sin id, publicación o fecha", id)
	}
	record := mysqlInfra.QuestionRecord{
		ConnectionID:   connectionID,
		ExternalID:     id,
		ItemExternalID: itemID,
		Status:         normalizeStatus(question.Status),
		// Una pregunta moderada llega sin texto: no borra el guardado.
		QuestionText: optional(question.Text),
		AskedAt:      *askedAt,
	}
	if question.Answer != nil {
		record.AnswerText = optional(question.Answer.Text)
		record.AnsweredAt = parseTime(question.Answer.DateCreated)
	}
	return record, nil
}

func normalizeStatus(external string) string {
	status := strings.ToLower(strings.TrimSpace(external))
	if slices.Contains(knownStatuses, status) {
		return status
	}
	return StatusUnknown
}

func parseTime(value string) *time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	return &parsed
}

func optional(value string) *string {
	if value = strings.TrimSpace(value); value == "" {
		return nil
	}
	return &value
}
