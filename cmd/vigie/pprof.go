package main

import (
	"log/slog"
	"net/http"
	_ "net/http/pprof" //nolint:gosec // opt-in via --pprof, for profiling only
	"time"
)

// startPprof serves net/http/pprof on addr (--pprof), for profiling only.
func startPprof(addr string) {
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			slog.Warn("pprof server stopped", "err", err)
		}
	}()
}
