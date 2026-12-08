package app

import (
	"io"
	"log/slog"
)

// NewLogger returns the process logger: JSON lines at the configured level.
// Logs carry client addresses and account names (see docs/logging.md), so
// keep them as private as the database.
func NewLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}
