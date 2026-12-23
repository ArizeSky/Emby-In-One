package backend

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"time"
)

const (
	adminMetricsPath = "/admin/api/metrics"
	// At or below this memory size the panel recommends the low profile.
	lowProfileHintMemory = 2 << 30
)

// mediaBytesForwarded counts every media byte copyStreamBody wrote to a client.
// It is process-wide, like the CPU and memory figures shown next to it.
var mediaBytesForwarded atomic.Int64

type appMetrics struct {
	startedAt time.Time
	inFlight  atomic.Int64
}

// inFlightMiddleware counts requests from arrival until the last body byte, so a
// playing stream or an open event stream stays in the figure. The panel's own
// polling is left out: it would always report itself.
func (a *App) inFlightMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/emby") == adminMetricsPath {
			next.ServeHTTP(w, r)
			return
		}
		a.metrics.inFlight.Add(1)
		defer a.metrics.inFlight.Add(-1)
		next.ServeHTTP(w, r)
	})
}

// handleAdminMetrics returns one sample. CPU seconds and forwarded bytes are
// cumulative; the panel divides their growth by the growth of uptimeMs.
func (a *App) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	host := currentHostSample()
	uptime := time.Since(a.metrics.startedAt)
	forwarded := mediaBytesForwarded.Load()

	running := a.Upstream.startupProfile
	if running == "" {
		running = standardProfile
	}
	playing, _ := a.PlaybackLimiter.Snapshot()
	limits := a.limits()
	browse := a.catalogBrowse.Stats()
	snapshotEntries, snapshotBytes := a.catalogSnapshots.usage()

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"startedAt": a.metrics.startedAt.UTC().Format(time.RFC3339Nano),
		"uptimeMs":  uptime.Milliseconds(),
		"process": map[string]any{
			"cores":      host.ProcessCores,
			"cpuSeconds": host.ProcessCPUSeconds,
			"memory":     host.ProcessMemory,
			"runtime":    readGoRuntimeStats(),
		},
		"system":         map[string]any{"cpu": host.CPU, "memory": host.Memory},
		"inFlight":       a.metrics.inFlight.Load(),
		"forwardedBytes": forwarded,
		"databaseBytes":  databaseBytes(cfg.DataDir),
		"idMappings":     a.IDStore.Stats().MappingCount,
		"caches": map[string]any{
			"snapshots": cacheUsage(snapshotEntries, snapshotBytes, limits.snapshotBytes),
			"browse":    cacheUsage(browse.Entries, browse.Bytes, limits.browseBytes),
		},
		"profile": map[string]any{
			"running":    running,
			"saved":      cfg.Server.ResourceProfile,
			"lowReasons": lowProfileReasons(cfg.Server, running, host),
		},
		"canRestart": a.canRestart(),
		"playing":    len(playing),
	})
}

func cacheUsage(entries int, bytes, maxBytes int64) map[string]any {
	return map[string]any{"entries": entries, "bytes": bytes, "maxBytes": maxBytes}
}

// lowProfileReasons names what the machine is short of: "cpu", "memory", or
// nothing when the low profile is not worth recommending. It only advises. Two
// cores with enough memory run the standard profile well, and an unknown memory
// size is no reason to advise.
func lowProfileReasons(server ServerConfig, running string, host hostSample) []string {
	reasons := []string{}
	if server.ResourceHintDismissed || server.ResourceProfile == lowProfile || running == lowProfile {
		return reasons
	}
	if host.ProcessCores < 2 {
		reasons = append(reasons, "cpu")
	}
	if host.Limits.memory > 0 && host.Limits.memory <= lowProfileHintMemory {
		reasons = append(reasons, "memory")
	}
	return reasons
}

// databaseBytes includes the write-ahead log, which holds committed data until
// the next checkpoint. It is nil when no database file exists.
func databaseBytes(dataDir string) *int64 {
	base := filepath.Join(dataDir, "mappings.db")
	info, err := os.Stat(base)
	if err != nil {
		return nil
	}
	total := info.Size()
	if wal, err := os.Stat(base + "-wal"); err == nil {
		total += wal.Size()
	}
	return &total
}

type goRuntimeStats struct {
	Goroutines    uint64  `json:"goroutines"`
	HeapBytes     uint64  `json:"heapBytes"`
	GCCount       int64   `json:"gcCount"`
	LastGCPauseMs float64 `json:"lastGcPauseMs"`
}

// readGoRuntimeStats uses runtime/metrics because runtime.ReadMemStats stops the
// world, which a two-second poll should not do to running streams.
func readGoRuntimeStats() goRuntimeStats {
	samples := []metrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
	}
	metrics.Read(samples)
	var stats goRuntimeStats
	for i, target := range []*uint64{&stats.Goroutines, &stats.HeapBytes} {
		if samples[i].Value.Kind() == metrics.KindUint64 {
			*target = samples[i].Value.Uint64()
		}
	}
	var gc debug.GCStats
	debug.ReadGCStats(&gc)
	stats.GCCount = gc.NumGC
	if len(gc.Pause) > 0 {
		stats.LastGCPauseMs = float64(gc.Pause[0]) / float64(time.Millisecond)
	}
	return stats
}
