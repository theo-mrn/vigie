package main

import "testing"

// TestRootArgs: "vigie ." is "vigie"; any other argument is an unknown
// command.
func TestRootArgs(t *testing.T) {
	cmd := newRootCmd()
	for _, args := range [][]string{nil, {"."}} {
		if err := cmd.Args(cmd, args); err != nil {
			t.Errorf("vigie %v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"foo"}, {".", "x"}} {
		if err := cmd.Args(cmd, args); err == nil {
			t.Errorf("vigie %v accepted", args)
		}
	}
}
