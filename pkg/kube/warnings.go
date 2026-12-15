package kube

// warnings.go decides what happens to the API server's warning headers (D-033, P04 D4). One
// predicate serves both programs: the CLI prints the warnings it keeps, the operator logs them.

import (
	"log/slog"
	"strings"

	"k8s.io/client-go/rest"
)

// KeepWarning reports whether an API server's warning is worth showing (D-033): its code is 299, its
// text isn't empty, and it doesn't start with "autopilot-". GKE Autopilot warns on every apply that it
// added tolerations or default resources; those are expected and harmless. client-go itself drops a
// warning with any other code, or with no text.
func KeepWarning(code int, text string) bool {
	return code == 299 && text != "" && !strings.HasPrefix(text, "autopilot-")
}

// LogWarnings is a warning handler for a rest.Config that logs each warning KeepWarning keeps to log
// as one WARN line, with the message "api warning" and the text as the field "warning", and drops the
// others (docs/design/operator.md, "Logs"; P04 D4). The operator installs it on the config it builds
// every client from.
func LogWarnings(log *slog.Logger) rest.WarningHandler {
	return warningLogger{log: log}
}

// warningLogger is the handler LogWarnings returns: it logs the warnings KeepWarning keeps and
// drops the rest.
type warningLogger struct {
	log *slog.Logger
}

func (h warningLogger) HandleWarningHeader(code int, _ string, text string) {
	if !KeepWarning(code, text) {
		return
	}
	h.log.Warn("api warning", "warning", text)
}
