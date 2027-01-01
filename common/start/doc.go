// Package start is what a program does between its flags and its stop: the memory limit of Go ([MemoryLimit]), the wait for what is
// not there yet ([Wait], [Temporary]), the health answers ([Live], [Ready]) and the ordered stop of its listeners ([Unit], [HTTP],
// [Run]). The wait for a UNIX socket is socket.WaitFor, of the module atoom.id/socket.
//
// Each of them is a call that the program makes: nothing here owns main, and an import opens and starts nothing, so a program that
// locks its memory may import the package before it does. It links no telemetry SDK. Wherever a logger is asked for, nil is
// slog.Default().
package start

import "log/slog"

// logger is the logger that a caller gave, or the default one.
func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}
