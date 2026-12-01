package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// NewQuestionDTO es una pregunta recién registrada y sin responder.
type NewQuestionDTO struct {
	ID             int64
	ConnectionName string
	ItemExternalID string
	ItemTitle      string
	ItemPermalink  string
	SKU            string
	Text           string
	AskedAt        time.Time
	// RegisteredAt es cuando la sincronización la guardó por primera vez.
	RegisteredAt time.Time
}

// NewQuestions devuelve las preguntas sin responder, hechas en los últimos
// maxAge y guardadas en los últimos registeredWithin. Solo cuentan las
// posteriores a la primera sincronización de su conexión: así la carga inicial
// no se avisa.
func (r *NotificationQueryRepository) NewQuestions(ctx context.Context, maxAge, registeredWithin time.Duration) ([]NewQuestionDTO, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT q.id, cc.name, q.item_external_id, q.item_title, q.item_permalink, p.sku,
		       q.question_text, q.asked_at, q.created_at
		FROM ecom_questions q
		JOIN ecom_channel_connections cc ON cc.id = q.connection_id
		JOIN ecom_question_sync_state st ON st.connection_id = q.connection_id
		LEFT JOIN ecom_products p ON p.id = q.product_id AND p.deleted_at IS NULL
		WHERE q.asked_at >= NOW() - INTERVAL ? SECOND
		  AND q.created_at >= NOW() - INTERVAL ? SECOND
		  AND q.asked_at >= st.created_at
		  AND q.status = 'unanswered' AND q.deleted_at IS NULL
		ORDER BY q.asked_at, q.id
	`, int64(maxAge.Seconds()), int64(registeredWithin.Seconds()))
	if err != nil {
		return nil, fmt.Errorf("listing new questions: %w", err)
	}
	return scanRows(rows, func(rows *sql.Rows, q *NewQuestionDTO) error {
		var title, permalink, sku, text sql.NullString
		if err := rows.Scan(&q.ID, &q.ConnectionName, &q.ItemExternalID, &title, &permalink, &sku,
			&text, &q.AskedAt, &q.RegisteredAt); err != nil {
			return fmt.Errorf("reading new question: %w", err)
		}
		q.ItemTitle, q.ItemPermalink, q.SKU, q.Text = title.String, permalink.String, sku.String, text.String
		return nil
	})
}
