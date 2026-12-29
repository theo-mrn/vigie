package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// WriteFingerprint identifies what a k8s/patch, k8s/apply or k8s/delete
// request writes: its method and params, minus what does not change the
// write (reason, dryRun, runToken) and the context, which the run token
// already fixes. Hosts use it to recognize, during "action/run", the exact
// writes the plugin previewed and the user confirmed (specification §13.1).
func WriteFingerprint(method string, params json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return "", fmt.Errorf("protocol: write params: %w", err)
	}
	for _, k := range [...]string{"reason", "dryRun", "runToken", "context"} {
		delete(m, k)
	}
	canonical, err := json.Marshal(m) // object keys are sorted
	if err != nil {
		return "", fmt.Errorf("protocol: write params: %w", err)
	}
	sum := sha256.Sum256(append([]byte(method+"\x00"), canonical...))
	return hex.EncodeToString(sum[:]), nil
}
