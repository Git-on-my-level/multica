package agentsecret

import (
	"crypto/sha256"
	"encoding/binary"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// AgentColumnsFingerprint hashes both plaintext and sealed forms of an agent's
// secret-bearing config columns for change detection (e.g. autopilot schedule
// recovery revision checks). It never returns raw column bytes or treats sealed
// placeholders as configuration.
func AgentColumnsFingerprint(a db.Agent) [32]byte {
	h := sha256.New()
	writeField := func(b []byte) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
		h.Write(lenBuf[:])
		h.Write(b)
	}
	writeField(a.CustomEnv)
	writeField(a.CustomEnvSealed)
	writeField(a.CustomArgs)
	writeField(a.CustomArgsSealed)
	writeField(a.McpConfig)
	writeField(a.McpConfigSealed)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}
