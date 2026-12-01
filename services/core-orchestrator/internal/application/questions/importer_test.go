package questions

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	mercadoLibreInfra "core-orchestrator/internal/infrastructure/marketplace/mercadolibre"
	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

type fakeAPI struct {
	unanswered []mercadoLibreInfra.Question
	// all va de la más nueva a la más antigua.
	all       []mercadoLibreInfra.Question
	byID      map[string]mercadoLibreInfra.Question
	searchErr error
	itemsErr  error
	itemCalls [][]string
	lookups   []string
	offsets   []int
}

func (f *fakeAPI) SellerID(context.Context, int64) (int64, error) { return 99, nil }

func (f *fakeAPI) Search(_ context.Context, _ int64, params mercadoLibreInfra.SearchQuestionsParams) (*mercadoLibreInfra.QuestionsPage, error) {
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	source := f.all
	if params.Status == externalUnanswered {
		source = f.unanswered
	} else {
		f.offsets = append(f.offsets, params.Offset)
	}
	start := min(params.Offset, len(source))
	end := min(start+params.Limit, len(source))
	return &mercadoLibreInfra.QuestionsPage{Total: len(source), Questions: source[start:end]}, nil
}

func (f *fakeAPI) Question(_ context.Context, _ int64, id string) (*mercadoLibreInfra.Question, error) {
	f.lookups = append(f.lookups, id)
	question, ok := f.byID[id]
	if !ok {
		return nil, &mercadoLibreInfra.SalesAPIError{Resource: "questions", Status: http.StatusNotFound, Err: errors.New("not found")}
	}
	return &question, nil
}

func (f *fakeAPI) Items(_ context.Context, _ int64, ids []string) ([]mercadoLibreInfra.ItemBrief, error) {
	f.itemCalls = append(f.itemCalls, slices.Clone(ids))
	if f.itemsErr != nil {
		return nil, f.itemsErr
	}
	briefs := make([]mercadoLibreInfra.ItemBrief, 0, len(ids))
	for _, id := range ids {
		briefs = append(briefs, mercadoLibreInfra.ItemBrief{ID: id, Title: "Título " + id})
	}
	return briefs, nil
}

type fakeStore struct {
	pending []string
	saved   map[string]mysqlInfra.QuestionRecord
	deleted []string
	saveErr error
}

func (f *fakeStore) Save(_ context.Context, record mysqlInfra.QuestionRecord, _ *int64, _ time.Time) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved[record.ExternalID] = record
	return nil
}

func (f *fakeStore) FindPendingExternalIDs(context.Context, int64) ([]string, error) {
	return f.pending, nil
}

func (f *fakeStore) FindKnownItems(context.Context, int64, []string) (map[string]mysqlInfra.QuestionItemDTO, error) {
	return map[string]mysqlInfra.QuestionItemDTO{"MLM-KNOWN": {Title: "Guardado"}}, nil
}

func (f *fakeStore) MarkDeleted(_ context.Context, _ int64, id string, _ *int64, _ time.Time) error {
	f.deleted = append(f.deleted, id)
	return nil
}

type fakeProducts struct{}

func (fakeProducts) FindProductIDByListing(_ context.Context, _ int64, itemID string) (*int64, error) {
	if itemID == "MLM-KNOWN" {
		id := int64(7)
		return &id, nil
	}
	return nil, nil
}

func question(id, item, status string, asked time.Time) mercadoLibreInfra.Question {
	return mercadoLibreInfra.Question{
		ID: mercadoLibreInfra.FlexString(id), ItemID: mercadoLibreInfra.FlexString(item),
		Status: status, Text: "¿Le queda?", DateCreated: asked.Format(time.RFC3339),
	}
}

func newImporter(api *fakeAPI, store *fakeStore) *importer {
	store.saved = map[string]mysqlInfra.QuestionRecord{}
	return &importer{store: store, products: fakeProducts{}, api: api, now: func() time.Time { return testNow }}
}

func TestImportCollectsUnansweredRecentAndPending(t *testing.T) {
	old := testNow.AddDate(0, 0, -90)
	api := &fakeAPI{
		// Una pendiente anterior a la ventana también se importa.
		unanswered: []mercadoLibreInfra.Question{question("1", "MLM-KNOWN", "UNANSWERED", old)},
		all: []mercadoLibreInfra.Question{
			question("2", "MLM-NEW", "ANSWERED", testNow.Add(-time.Hour)),
			question("3", "MLM-NEW", "ANSWERED", old),
		},
		byID: map[string]mercadoLibreInfra.Question{"4": question("4", "MLM-NEW", "CLOSED_UNANSWERED", old)},
	}
	store := &fakeStore{pending: []string{"1", "4", "5"}}

	outcome := newImporter(api, store).run(context.Background(), 1, testNow.AddDate(0, 0, -30), nil)

	if !outcome.complete || outcome.saved != 3 || outcome.failed != 0 || len(outcome.messages) != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	if _, ok := store.saved["3"]; ok {
		t.Error("a question older than the window was imported")
	}
	if got := store.saved["4"].Status; got != StatusClosedUnanswered {
		t.Errorf("pending status = %q", got)
	}
	// La 1 ya vino en la búsqueda; la 5 ya no existe.
	if !slices.Equal(api.lookups, []string{"4", "5"}) || !slices.Equal(store.deleted, []string{"5"}) {
		t.Errorf("lookups = %v, deleted = %v", api.lookups, store.deleted)
	}
	known := store.saved["1"]
	if known.ProductID == nil || *known.ProductID != 7 || *known.ItemTitle != "Guardado" {
		t.Errorf("known item record = %+v", known)
	}
	// El título ya guardado no se vuelve a pedir y cada publicación va una vez.
	if len(api.itemCalls) != 1 || !slices.Equal(api.itemCalls[0], []string{"MLM-NEW"}) {
		t.Errorf("item calls = %v", api.itemCalls)
	}
}

func TestImportStopsPagingAtTheWindow(t *testing.T) {
	api := &fakeAPI{}
	for i := range 3 * pageSize {
		asked := testNow.Add(-time.Duration(i) * time.Hour)
		api.all = append(api.all, question("q"+asked.Format("0102150405"), "MLM-KNOWN", "ANSWERED", asked))
	}
	store := &fakeStore{}

	outcome := newImporter(api, store).run(context.Background(), 1, testNow.Add(-time.Duration(pageSize+10)*time.Hour), nil)

	if outcome.saved != pageSize+11 {
		t.Errorf("saved = %d", outcome.saved)
	}
	if !slices.Equal(api.offsets, []int{0, pageSize}) {
		t.Errorf("offsets = %v", api.offsets)
	}
}

func TestImportDoesNotCompleteWhenSearchOrSaveFail(t *testing.T) {
	failedSearch := newImporter(&fakeAPI{searchErr: errors.New("boom")}, &fakeStore{pending: []string{"1"}}).
		run(context.Background(), 1, testNow, nil)
	if failedSearch.complete || len(failedSearch.messages) == 0 {
		t.Errorf("search failure outcome = %+v", failedSearch)
	}

	api := &fakeAPI{unanswered: []mercadoLibreInfra.Question{question("1", "MLM-KNOWN", "UNANSWERED", testNow)}}
	store := &fakeStore{saveErr: errors.New("db down")}
	failedSave := newImporter(api, store).run(context.Background(), 1, testNow, nil)
	if failedSave.complete || failedSave.failed != 1 || failedSave.saved != 0 {
		t.Errorf("save failure outcome = %+v", failedSave)
	}
}

func TestImportSavesQuestionsWithoutItemTitles(t *testing.T) {
	api := &fakeAPI{
		unanswered: []mercadoLibreInfra.Question{question("1", "MLM-NEW", "UNANSWERED", testNow)},
		itemsErr:   errors.New("403"),
	}
	store := &fakeStore{}

	outcome := newImporter(api, store).run(context.Background(), 1, testNow, nil)

	if !outcome.complete || outcome.saved != 1 || store.saved["1"].ItemTitle != nil {
		t.Errorf("outcome = %+v", outcome)
	}
	if len(outcome.messages) != 1 || !strings.Contains(outcome.messages[0], "títulos") {
		t.Errorf("messages = %v", outcome.messages)
	}
}

func TestMapQuestion(t *testing.T) {
	moderated := question("1", "MLM1", "SOMETHING_NEW", testNow)
	moderated.Text = ""
	record, err := mapQuestion(1, moderated)
	if err != nil || record.Status != StatusUnknown || record.QuestionText != nil || record.AnsweredAt != nil {
		t.Errorf("record = %+v, err = %v", record, err)
	}
	if _, err := mapQuestion(1, mercadoLibreInfra.Question{ID: "1", ItemID: "MLM1"}); err == nil {
		t.Error("a question without date was accepted")
	}
}

func TestIsDueRetriesWithoutHammering(t *testing.T) {
	ago := func(d time.Duration) *time.Time { value := testNow.Add(-d); return &value }
	if !isDue(nil, nil, testNow, time.Hour) {
		t.Error("a new connection must run")
	}
	if isDue(ago(time.Minute), ago(time.Minute), testNow, 15*time.Minute) {
		t.Error("ran again before the interval")
	}
	if !isDue(ago(16*time.Minute), ago(16*time.Minute), testNow, 15*time.Minute) {
		t.Error("the interval passed")
	}
	if isDue(nil, ago(10*time.Minute), testNow, 4*time.Hour) {
		t.Error("a failing connection retried too soon")
	}
}
