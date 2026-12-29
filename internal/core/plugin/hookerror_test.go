package plugin

import (
	"errors"
	"fmt"
	"testing"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// TestHookError: the user reads what the plugin said, once.
func TestHookError(t *testing.T) {
	forbidden := protocol.NewError(protocol.CodeForbidden, "no right to patch")
	for _, c := range []struct {
		err  error
		want string
	}{
		{protocol.ToError(errors.New("suspend it first")), "plugin x: suspend it first"},
		{forbidden, "plugin x: Forbidden: no right to patch"},
		{protocol.ToError(fmt.Errorf("web: %w", forbidden)), "plugin x: web: Forbidden: no right to patch"},
		{errors.New("crashed"), "plugin x: crashed"},
	} {
		err := hookError{"x", c.err}
		if err.Error() != c.want {
			t.Errorf("got %q, want %q", err, c.want)
		}
		if !errors.Is(err, c.err) {
			t.Errorf("%v does not unwrap", err)
		}
	}
	if !protocol.IsCode(hookError{"x", protocol.ToError(fmt.Errorf("web: %w", forbidden))}, protocol.CodeForbidden) {
		t.Error("the code of a wrapped error is lost")
	}
}
