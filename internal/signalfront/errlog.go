package signalfront

import (
	"log"
	"log/slog"
	"strings"
)

// newTLSErrorLog sends the HTTP server's own messages (mostly failed TLS
// handshakes, which say why a console turned the certificate down) to the
// panel's log.
func newTLSErrorLog(port int) *log.Logger {
	return log.New(writerFunc(func(p []byte) (int, error) {
		slog.Info("HTTPS signaling front", "port", port, "message", strings.TrimSpace(string(p)))
		return len(p), nil
	}), "", 0)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
