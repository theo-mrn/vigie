//go:build !unix

package main

// redirectStderr is a no-op where fd redirection is not available.
func redirectStderr(string) (func(), error) { return func() {}, nil }
