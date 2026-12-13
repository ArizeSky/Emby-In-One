package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"time"
)

// pprofAddrEnv opts into the Go profiling endpoints. It is off by default and
// accepts only a loopback address, so profiles are reachable from the host
// itself (for example through an SSH session), never from the network.
const pprofAddrEnv = "EIO_PPROF_ADDR"

func startPprof(stderr io.Writer) {
	addr := os.Getenv(pprofAddrEnv)
	if addr == "" {
		return
	}
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	if err != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		_, _ = fmt.Fprintf(stderr, "%s=%q ignored: a loopback host:port is required\n", pprofAddrEnv, addr)
		return
	}
	// Sample contended mutexes and blocking events cheaply enough to leave on.
	runtime.SetMutexProfileFraction(10)
	runtime.SetBlockProfileRate(int(100 * time.Microsecond))

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := server.ListenAndServe(); err != nil {
			_, _ = fmt.Fprintf(stderr, "pprof listener %s: %v\n", addr, err)
		}
	}()
}
