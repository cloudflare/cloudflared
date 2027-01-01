package logger

import (
	"bytes"
	stdjson "encoding/json"
	"log"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestRedirectStandardLogger(t *testing.T) {
	origOutput := log.Writer()
	origFlags := log.Flags()
	t.Cleanup(func() {
		log.SetOutput(origOutput)
		log.SetFlags(origFlags)
	})

	var buf bytes.Buffer
	out := zerolog.New(&buf).With().Timestamp().Logger()
	RedirectStandardLogger(&out)

	log.Printf("failed to sufficiently increase receive buffer size (was: 208 kiB, wanted: 7168 kiB, got: 416 kiB)")

	line := strings.TrimSpace(buf.String())
	if line == "" {
		t.Fatal("expected a log line to be written")
	}
	var event map[string]any
	if err := stdjson.Unmarshal([]byte(line), &event); err != nil {
		t.Fatalf("expected JSON log line, got %q: %v", line, err)
	}
	if event["level"] != "warn" {
		t.Errorf("expected level warn, got %v", event["level"])
	}
	msg, _ := event["message"].(string)
	if !strings.Contains(msg, "failed to sufficiently increase receive buffer size") {
		t.Errorf("unexpected message: %v", event["message"])
	}
	if strings.HasPrefix(line, "20") {
		t.Errorf("expected standard logger timestamp prefix to be removed: %q", line)
	}
}

func TestRedirectStandardLoggerNil(t *testing.T) {
	origOutput := log.Writer()
	t.Cleanup(func() { log.SetOutput(origOutput) })

	RedirectStandardLogger(nil)
	if log.Writer() != origOutput {
		t.Fatal("expected standard logger output to be unchanged when passed nil logger")
	}
}
