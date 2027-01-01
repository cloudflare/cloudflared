package logger

import (
	"log"
	"strings"

	"github.com/rs/zerolog"
)

// stdLogWriter forwards writes from the standard library's global logger into a
// zerolog logger so that messages logged via log.Printf (e.g. by quic-go) are
// emitted with cloudflared's configured format and level.
type stdLogWriter struct {
	logger *zerolog.Logger
}

func (w *stdLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\n")
	if msg != "" {
		w.logger.Warn().Msg(msg)
	}
	return len(p), nil
}

// RedirectStandardLogger points the standard library's global logger at the
// provided zerolog logger. This keeps lines that dependencies such as quic-go
// write via log.Printf (for example the UDP receive buffer size warning) in
// cloudflared's configured output format, so `--output json` produces JSON on
// every line. It is intended to be called once during startup.
func RedirectStandardLogger(logger *zerolog.Logger) {
	if logger == nil {
		return
	}
	log.SetFlags(0)
	log.SetOutput(&stdLogWriter{logger: logger})
}
