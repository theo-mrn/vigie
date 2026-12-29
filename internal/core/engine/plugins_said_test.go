package engine

import (
	"errors"
	"fmt"
	"testing"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// TestSaid checks that the answer of a plugin is shown in its words, and
// that Vigie's own errors keep theirs.
func TestSaid(t *testing.T) {
	err := said(fmt.Errorf("x: %w", protocol.NewError(protocol.CodeInternalError, "no Falco pod found")))
	if err.Error() != "Not available: no Falco pod found" {
		t.Errorf("got %q", err)
	}
	var p *protocol.Error
	if !errors.As(err, &p) {
		t.Error("the cause is lost")
	}
	if err := said(protocol.NewError(protocol.CodeTimeout, "no answer")); err.Error() != "Timeout: no answer" {
		t.Errorf("got %q", err)
	}
}
