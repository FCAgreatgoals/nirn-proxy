package lib

import (
	"net/http"
	"net/http/pprof"
)

// StartProfileServer serves the profiles, on a port of their own.
func StartProfileServer(addr string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	logger.Info("Profiling endpoints loaded on " + addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		logger.Error(err)
	}
}
