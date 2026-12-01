package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Preguntas de compradores (ADR 0013).

// QuestionRecord es una pregunta tal como se va a guardar. Un campo nil
// significa "no se obtuvo" y no sobrescribe lo guardado.
type QuestionRecord struct {
	ConnectionID   int64
	ExternalID     string
	ItemExternalID string
	ItemTitle      *string
	ItemPermalink  *string
	ProductID      *int64
	Status         string
	QuestionText   *string
	AnswerText     *string
	AskedAt        time.Time
	AnsweredAt     *time.Time
}

// QuestionItemDTO son los datos de una publicación ya guardados.
type QuestionItemDTO struct {
	Title     string
	Permalink *string
}

type QuestionListItemDTO struct {
	ID             int64      `json:"id"`
	ConnectionID   int64      `json:"connectionId"`
	ConnectionName string     `json:"connectionName"`
	ItemExternalID string     `json:"itemExternalId"`
	ItemTitle      *string    `json:"itemTitle"`
	ItemPermalink  *string    `json:"itemPermalink"`
	ProductID      *int64     `json:"productId"`
	ProductSKU     *string    `json:"productSku"`
	Status         string     `json:"status"`
	QuestionText   *string    `json:"questionText"`
	AnswerText     *string    `json:"answerText"`
	AskedAt        time.Time  `json:"askedAt"`
	AnsweredAt     *time.Time `json:"answeredAt"`
}

type QuestionsFilter struct {
	ConnectionID int64
	Status       string
	Search       string
	Offset       int
	PageSize     int
}

type QuestionsRepository struct {
	db Querier
}

func NewQuestionsRepository(db Querier) *QuestionsRepository {
	return &QuestionsRepository{db: db}
}

// Save inserta o actualiza por (connection_id, external_id). Es una sola
// sentencia: no necesita transacción.
func (r *QuestionsRepository) Save(ctx context.Context, record QuestionRecord, actorID *int64, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ecom_questions (
			connection_id, external_id, item_external_id, item_title, item_permalink, product_id,
			status, question_text, answer_text, asked_at, answered_at, last_synced_at, created_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			item_title = COALESCE(VALUES(item_title), item_title),
			item_permalink = COALESCE(VALUES(item_permalink), item_permalink),
			product_id = COALESCE(VALUES(product_id), product_id),
			status = VALUES(status),
			question_text = COALESCE(VALUES(question_text), question_text),
			answer_text = COALESCE(VALUES(answer_text), answer_text),
			answered_at = COALESCE(VALUES(answered_at), answered_at),
			last_synced_at = VALUES(last_synced_at),
			updated_by = VALUES(created_by),
			deleted_at = NULL`,
		record.ConnectionID, record.ExternalID, record.ItemExternalID,
		clipPointer(record.ItemTitle, 255), clipPointer(record.ItemPermalink, 500), record.ProductID,
		record.Status, record.QuestionText, record.AnswerText, record.AskedAt, record.AnsweredAt, now, actorID,
	)
	if err != nil {
		return fmt.Errorf("error saving question %s: %w", record.ExternalID, err)
	}
	return nil
}

func clipPointer(value *string, max int) *string {
	if value == nil {
		return nil
	}
	clipped := truncate(*value, max)
	return &clipped
}

// FindPendingExternalIDs son las preguntas guardadas que todavía pueden
// cambiar de estado.
func (r *QuestionsRepository) FindPendingExternalIDs(ctx context.Context, connectionID int64) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT external_id FROM ecom_questions
		WHERE connection_id = ? AND status IN ('unanswered', 'under_review') AND deleted_at IS NULL
		ORDER BY asked_at DESC`, connectionID)
	if err != nil {
		return nil, fmt.Errorf("error listing pending questions: %w", err)
	}
	return scanRows(rows, func(rows *sql.Rows, id *string) error { return rows.Scan(id) })
}

// MarkDeleted registra que el marketplace ya no entrega la pregunta.
func (r *QuestionsRepository) MarkDeleted(ctx context.Context, connectionID int64, externalID string, actorID *int64, now time.Time) error {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE ecom_questions SET status = 'deleted', last_synced_at = ?, updated_by = ?
		WHERE connection_id = ? AND external_id = ?`,
		now, actorID, connectionID, externalID,
	); err != nil {
		return fmt.Errorf("error marking question %s as deleted: %w", externalID, err)
	}
	return nil
}

// FindKnownItems devuelve el título ya guardado de cada publicación, para no
// volver a pedirlo.
func (r *QuestionsRepository) FindKnownItems(ctx context.Context, connectionID int64, itemIDs []string) (map[string]QuestionItemDTO, error) {
	known := make(map[string]QuestionItemDTO, len(itemIDs))
	if len(itemIDs) == 0 {
		return known, nil
	}
	args := []any{connectionID}
	for _, id := range itemIDs {
		args = append(args, id)
	}
	rows, err := r.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT item_external_id, MAX(item_title), MAX(item_permalink)
		FROM ecom_questions
		WHERE connection_id = ? AND item_external_id IN (%s) AND item_title IS NOT NULL
		GROUP BY item_external_id`, placeholders(len(itemIDs))), args...)
	if err != nil {
		return nil, fmt.Errorf("error reading known question items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var item QuestionItemDTO
		if err := rows.Scan(&id, &item.Title, &item.Permalink); err != nil {
			return nil, fmt.Errorf("error scanning known question item: %w", err)
		}
		known[id] = item
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error reading known question items: %w", err)
	}
	return known, nil
}

func (r *QuestionsRepository) FindPaginated(ctx context.Context, filter QuestionsFilter) ([]QuestionListItemDTO, int64, error) {
	conditions := []string{"q.deleted_at IS NULL"}
	args := []any{}
	if filter.ConnectionID > 0 {
		conditions = append(conditions, "q.connection_id = ?")
		args = append(args, filter.ConnectionID)
	}
	if filter.Status != "" {
		conditions = append(conditions, "q.status = ?")
		args = append(args, filter.Status)
	}
	if filter.Search != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(filter.Search) + "%"
		conditions = append(conditions, "(q.question_text LIKE ? OR q.item_title LIKE ? OR q.item_external_id LIKE ? OR p.sku LIKE ?)")
		args = append(args, like, like, like, like)
	}
	from := `
		FROM ecom_questions q
		JOIN ecom_channel_connections cc ON cc.id = q.connection_id
		LEFT JOIN ecom_products p ON p.id = q.product_id AND p.deleted_at IS NULL
		WHERE ` + strings.Join(conditions, " AND ")

	var total int64
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*)"+from, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("error counting questions: %w", err)
	}

	rows, err := r.db.QueryContext(ctx, `
		SELECT q.id, q.connection_id, cc.name, q.item_external_id, q.item_title, q.item_permalink,
		       p.id, p.sku, q.status, q.question_text, q.answer_text, q.asked_at, q.answered_at`+
		from+` ORDER BY q.asked_at DESC, q.id DESC LIMIT ? OFFSET ?`,
		append(args, filter.PageSize, filter.Offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("error listing questions: %w", err)
	}
	questions, err := scanRows(rows, func(rows *sql.Rows, q *QuestionListItemDTO) error {
		return rows.Scan(&q.ID, &q.ConnectionID, &q.ConnectionName, &q.ItemExternalID, &q.ItemTitle, &q.ItemPermalink,
			&q.ProductID, &q.ProductSKU, &q.Status, &q.QuestionText, &q.AnswerText, &q.AskedAt, &q.AnsweredAt)
	})
	if err != nil {
		return nil, 0, err
	}
	return questions, total, nil
}
