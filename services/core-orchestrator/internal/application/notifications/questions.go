package notifications

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

const (
	// questionRegisteredWindow: cuánto después de registrarse todavía se avisa
	// una pregunta (cubre reinicios y caídas cortas).
	questionRegisteredWindow = 2 * time.Hour
	// questionMaxAge: una pregunta más antigua no es "nueva", aunque se
	// registre ahora.
	questionMaxAge = 72 * time.Hour

	// questionMaxRunes deja sitio al resto del mensaje.
	questionMaxRunes = 1000
)

type questionSource interface {
	NewQuestions(ctx context.Context, maxAge, registeredWithin time.Duration) ([]mysqlInfra.NewQuestionDTO, error)
}

// checkNewQuestions envía un aviso por cada pregunta sin responder registrada
// hace poco. La dedupe_key por pregunta impide repetirlo.
func (s *Service) checkNewQuestions(ctx context.Context) error {
	questions, err := s.questions.NewQuestions(ctx, questionMaxAge, questionRegisteredWindow)
	if err != nil {
		return err
	}
	for _, question := range questions {
		if err := s.notifyQuestion(ctx, question); err != nil {
			return fmt.Errorf("question %d: %w", question.ID, err)
		}
	}
	return nil
}

func (s *Service) notifyQuestion(ctx context.Context, question mysqlInfra.NewQuestionDTO) error {
	location := time.Local
	if settings, err := s.settings.Get(ctx); err == nil {
		if loaded, err := time.LoadLocation(settings.Timezone); err == nil {
			location = loaded
		}
	}
	return s.inUnit(ctx, func(tx unit) error {
		// Quien activa el aviso no recibe las preguntas registradas antes.
		return s.enqueue(ctx, tx, "question:"+strconv.FormatInt(question.ID, 10), notice{
			notificationType: TypeNewQuestion,
			since:            question.RegisteredAt,
			text:             questionText(question, location),
		})
	})
}

// questionText describe la pregunta sin identificar al comprador: el mensaje
// sale a un servicio externo (ADR 0013).
func questionText(question mysqlInfra.NewQuestionDTO, location *time.Location) string {
	var text strings.Builder
	fmt.Fprintf(&text, "❓ Pregunta nueva en %s\nFecha: %s",
		question.ConnectionName, question.AskedAt.In(location).Format("02/01/2006 15:04"))

	item := question.ItemTitle
	if item == "" {
		item = question.ItemExternalID
	}
	fmt.Fprintf(&text, "\nPublicación: %s", truncate(item, 150))
	if question.SKU != "" {
		fmt.Fprintf(&text, "\nSKU: %s", question.SKU)
	}
	if question.Text != "" {
		fmt.Fprintf(&text, "\n\n“%s”", truncate(question.Text, questionMaxRunes))
	}
	if question.ItemPermalink != "" {
		fmt.Fprintf(&text, "\n\n%s", question.ItemPermalink)
	}
	return text.String()
}
