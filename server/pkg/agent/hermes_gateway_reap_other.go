//go:build !linux

package agent

// Other platforms retain their existing Hermes CLI and job-object cleanup.
// The start-time record used by the Linux fallback is procfs-specific.
func prepareHermesTaskGatewayReap(string) func() error {
	return func() error { return nil }
}
