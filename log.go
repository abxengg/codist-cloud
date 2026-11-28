package cloud

import "log/slog"

// logger is the program's logger, marked with this library's name. The program chooses the level and format.
func logger() *slog.Logger { return slog.Default().With("lib", "cloud") }
