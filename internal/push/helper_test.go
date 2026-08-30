package push

import (
	"io"
	"log/slog"
)

// quietLogger keeps the sending, which happens in the background, out of the
// test output.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
