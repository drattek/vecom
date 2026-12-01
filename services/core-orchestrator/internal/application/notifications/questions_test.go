package notifications

import (
	"strings"
	"testing"
	"time"

	mysqlInfra "core-orchestrator/internal/infrastructure/mysql"
)

func TestQuestionText(t *testing.T) {
	full := questionText(mysqlInfra.NewQuestionDTO{
		ConnectionName: "Vegusa ML", ItemExternalID: "MLM1", ItemTitle: "Balata delantera",
		ItemPermalink: "https://articulo.mercadolibre.com.mx/MLM-1", SKU: "BAL-1",
		Text: "¿Le queda a mi equipo?", AskedAt: testNow,
	}, time.UTC)
	for _, want := range []string{"Vegusa ML", "Balata delantera", "SKU: BAL-1", "“¿Le queda a mi equipo?”", "https://articulo"} {
		if !strings.Contains(full, want) {
			t.Errorf("message lacks %q:\n%s", want, full)
		}
	}

	bare := questionText(mysqlInfra.NewQuestionDTO{ConnectionName: "Vegusa ML", ItemExternalID: "MLM1", AskedAt: testNow}, time.UTC)
	if !strings.Contains(bare, "Publicación: MLM1") || strings.Contains(bare, "SKU") || strings.Contains(bare, "“") {
		t.Errorf("message without data:\n%s", bare)
	}

	long := questionText(mysqlInfra.NewQuestionDTO{Text: strings.Repeat("a", 3*questionMaxRunes), AskedAt: testNow}, time.UTC)
	if len([]rune(long)) > maxMessageRunes {
		t.Errorf("message has %d runes", len([]rune(long)))
	}
}
