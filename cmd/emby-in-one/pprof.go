package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// pprofAddrEnv opts into the Go profiling endpoints. It is off by default and
// accepts only a loopback address, so profiles are reachable from the host
// itself (for example through an SSH session), never from the network.
const pprofAddrEnv = "EIO_PPROF_ADDR"

func pprofLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp != nil && tcp.IP.IsLoopback()
}

func limitPprofSeconds(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Profile, trace and the delta profiles under Index all read FormValue;
		// trace also accepts fractional seconds.
		if seconds, _ := strconv.ParseFloat(r.FormValue("seconds"), 64); seconds > 60 {
			r.Form.Set("seconds", "60")
		}
		next(w, r)
	}
}

// Restrict browser Host values as well as the local bind address.
func pprofLocalHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
		}
		if !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
			http.Error(w, "Invalid diagnostic host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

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
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pprof listener %s: %v\n", addr, err)
		return
	}
	// Check the actual bind address too: localhost is resolved by the host.
	if !pprofLoopback(listener.Addr()) {
		_ = listener.Close()
		_, _ = fmt.Fprintf(stderr, "%s=%q ignored: a loopback host:port is required\n", pprofAddrEnv, addr)
		return
	}
	// Sample contended mutexes and blocking events cheaply enough to leave on.
	runtime.SetMutexProfileFraction(10)
	runtime.SetBlockProfileRate(int(100 * time.Microsecond))

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", limitPprofSeconds(pprof.Index))
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", limitPprofSeconds(pprof.Profile))
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", limitPprofSeconds(pprof.Trace))
	server := &http.Server{Addr: addr, Handler: pprofLocalHost(mux), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := server.Serve(listener); err != nil {
			_, _ = fmt.Fprintf(stderr, "pprof listener %s: %v\n", addr, err)
		}
	}()
}
