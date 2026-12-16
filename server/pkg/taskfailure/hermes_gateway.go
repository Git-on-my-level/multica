package taskfailure

const (
	hermesGatewayResumeDeadline = `hermes session/resume failed: session/resume: Internal error (code=-32603, data={"details":"Gateway starting: deadline"})`
	hermesGatewayNewDeadline    = `hermes session/new failed: session/new: Internal error (code=-32603, data={"details":"Gateway starting: deadline"})`
)

// HermesGatewayStartingDeadline matches only Hermes' explicit transient failure
// before session/new or session/resume has landed. Extra evidence stays fail-fast.
func HermesGatewayStartingDeadline(raw string) bool {
	return raw == hermesGatewayResumeDeadline || HermesGatewayNewSessionStartingDeadline(raw)
}

// HermesGatewayNewSessionStartingDeadline distinguishes startup before any
// prompt from a resume that must preserve its existing session.
func HermesGatewayNewSessionStartingDeadline(raw string) bool {
	return raw == hermesGatewayNewDeadline
}
