package backend

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// App is the main application struct holding all shared dependencies.
type App struct {
	profile         resourceProfile
	metrics         appMetrics
	restart         restartControl
	catalogSlots    chan struct{}
	stalledSlot     chan struct{} // set with catalogSlots; see upstream_stall.go
	Version         string
	ConfigStore     *ConfigStore
	Logger          *Logger
	IDStore         *IDStore
	Identity        *ClientIdentityService
	UALibrary       *UALibraryStore
	Auth            *AuthManager
	Upstream        *UpstreamPool
	UserStore       *UserStore
	WatchStore      *WatchStore
	HiddenLibraries *HiddenLibraryStore
	// UpstreamActivity persists per-server confirmed playback summaries. It is
	// nil when the shared SQLite database or the schema is unavailable; every
	// call site stays nil-safe and never turns that into "disabled".
	UpstreamActivity *UpstreamActivityStore
	// ThemeStore owns the /web theme catalog, the anonymous site default and
	// per-user appearance preferences. It is nil when the shared SQLite handle
	// or the resource root is unusable; handlers stay nil-safe, /web falls back
	// to the builtin theme and writes report 503 instead of a fake success.
	ThemeStore *ThemeStore
	// ClientPreferences persists the Emby clients' DisplayPreferences and
	// UserSettings objects. It is nil when the shared SQLite handle or its schema
	// is unavailable; the preference handlers then answer 503 rather than let a
	// write look saved.
	ClientPreferences *clientPreferencesStore
	// LocalMediaLists persists proxy-local personal playlists and the
	// administrator-managed shared collections. It is nil when the shared SQLite
	// handle or its schema is unavailable; list routes then answer 503 instead of
	// pretending a write was saved, and no local container ID resolves.
	LocalMediaLists *localMediaListsStore
	// Backup creates and stores backups and prepares a restore. It is nil when
	// its settings file is unreadable; the backup routes then answer 503.
	Backup *backupService
	// activityTracker owns the bounded in-memory session accumulation, and the
	// scope/policy/health helpers are safe on their zero value.
	activityTracker  *upstreamActivityTracker
	activityScopes   upstreamActivityScopeGuard
	activityPolicies upstreamActivityPolicyCache
	activityHealth   upstreamActivityHealth
	// replicaDemotions moves copies that recently answered item-detail 404
	// behind their healthy siblings (memory-only; zero value ready).
	replicaDemotions     replicaDemotions
	libraryCache         *upstreamLibraryCache
	PlaybackLimiter      *PlaybackLimiter
	StreamResources      *streamResourceStore
	PlaybackIdentities   *playbackIdentityStore
	PlaybackCapabilities *playbackCapabilityStore
	// PlaybackHandoffs owns the short-lived external-player tickets and the
	// frozen single-source attempt behind each of them. Memory-only: a restart
	// invalidates every handed-over link.
	PlaybackHandoffs *playbackHandoffStore
	// WatchRooms owns the process-local "一起看" rooms, their bounded event
	// rings and SSE subscribers. Memory-only: every room ends with the process,
	// and Close removes the ticker and every live connection.
	WatchRooms *watchRoomStore
	// watchRoomSSERevalidate overrides the periodic access re-check interval of
	// a live room stream. Zero keeps watchRoomSSERevalidateDefault; tests shorten
	// it so the frozen-source hidden-library/parental re-check is exercised
	// without waiting twenty seconds.
	watchRoomSSERevalidate time.Duration
	// EpisodeInventory is the shared, physical per-series episode catalog (N-4).
	// It is nil when the shared SQLite handle or its schema is unavailable; the
	// unplayed count then answers unknown instead of a shared upstream number.
	EpisodeInventory *episodeInventoryStore
	// episodeRefresher owns the bounded inventory refresh tasks. Close cancels and
	// waits for it before the SQLite handle goes away.
	episodeRefresher *episodeInventoryRefresher
	// sessionEvents is the per-item local progress-owner registry (B-1): it
	// decides which playback attempt may write the watch state of one item,
	// independently of the concurrency-slot owner. The field name is historical
	// and its type is the tracker (progress_owner.go). Nil in minimal test apps:
	// all methods are nil-safe and keep the receive-order behaviour.
	sessionEvents  *sessionEventTracker
	loginLimiter   loginRateLimiter
	noticeThrottle noticeThrottle
	// catalogSnapshots is this App's bounded, resumable raw catalog cache.
	// The zero value is ready to use; it owns no goroutine and never outlives
	// the App. Raw prefixes are cloned on the way out, so merge/parental code
	// cannot poison later requests.
	catalogSnapshots catalogSnapshotStore
	// catalogBrowse holds the frozen listing rounds a client pages through
	// (C-5). The zero value is ready to use: no goroutine, bounded memory, and
	// an expired round is simply gone.
	catalogBrowse catalogBrowseStore
	// latestLibrary holds the last raw answer per single-library Latest query,
	// used only while the upstream is slow or unavailable.
	latestLibrary latestLibraryStore
	// taxonomyWorksRounds 记录每个已冻结 /Persons/{name}/Credits 轮次对应的实体
	// 映射（虚拟 ID 与当时证明可见的副本）。续页直接复用该映射，避免每页重复执行
	// 名称解析和作品级可见性扫描；轮次存储仍独立校验 owner/查询/policy/content
	// view，因此它只影响性能，不改变可见性判定。零值可用，无后台 goroutine。
	taxonomyWorksRounds taxonomyWorksRoundTargets
	// seriesMetadata caches verified parent-series identity facts and conclusive
	// provider-id copy discoveries for this process (design §3.2). The zero value
	// is ready to use: it is bounded, owns no goroutine and is safe for
	// concurrent use. It never grants access on its own — every hit is used only
	// for a server this request may already query.
	seriesMetadata seriesMetadataCache
	// adminMutationMu serializes every handler that reads, validates and then
	// persists the config or the UA library, so two admin writes cannot each
	// base their change on a stale snapshot and overwrite one another.
	adminMutationMu sync.Mutex
	// seriesRepairMu allows one per-series repair at a time; a busy request
	// answers 409 instead of queueing behind the running repair.
	seriesRepairMu sync.Mutex
	// uaJobs* own the lifecycle of the targeted login jobs UA changes start:
	// jobs derive from uaJobsCtx so Close cancels them, and uaJobsWG lets
	// Close wait for the in-flight ones instead of leaving background logins
	// behind (execution plan §7.3).
	uaJobsCtx    context.Context
	uaJobsCancel context.CancelFunc
	uaJobsWG     sync.WaitGroup
	// bgWork* own the detached aggregation drains: a handler that expired into
	// the grace period leaves a goroutine that keeps writing ID mappings after
	// the response is gone. Close cancels them and waits before the SQLite
	// handle is taken away (S8), so a drain can never write into a closed db.
	bgWorkCtx    context.Context
	bgWorkCancel context.CancelFunc
	bgWorkWG     sync.WaitGroup
	// closeOnce makes Close idempotent: the first call performs the ordered
	// teardown and records its error, later calls return that same result instead
	// of re-running the shutdown against already-closed stores.
	closeOnce sync.Once
	// listener is already open after a restore; otherwise Run opens its own.
	listener net.Listener
	closeErr error
	// evictCtx/evictCancel own the periodic stream-state/limiter eviction loop.
	// They are created with the App (not inside Run) so Close can stop the loop
	// with the same ownership discipline regardless of whether Run ever started,
	// and so no goroutine-visible field is assigned without synchronisation.
	evictCtx    context.Context
	evictCancel context.CancelFunc
	evictWG     sync.WaitGroup
}

func NewApp() (*App, error) {
	configStore, err := LoadConfigStore()
	if err != nil {
		return nil, err
	}
	cfg := configStore.Snapshot()
	logger := NewLogger(LogConfig{DataDir: cfg.DataDir})
	if cfg.globalPlaybackDirectIgnored {
		logger.Warnf("playback.mode \"direct\" is not supported globally; using proxy")
	}
	logTimeoutNotice(logger, cfg.Timeouts)
	profile := profileFor(cfg.Server.ResourceProfile)
	if cfg.Server.ResourceProfile == lowProfile {
		applyLowRuntime(logger)
	}
	upstreamIDs := make([]string, len(cfg.Upstream))
	for i, u := range cfg.Upstream {
		upstreamIDs[i] = u.ID
	}
	idStore, err := newIDStoreWithProfile(cfg.DataDir, logger, profile, upstreamIDs...)
	if err != nil {
		_ = logger.Close()
		return nil, err
	}
	identity := NewClientIdentityServiceFromDetectedConfig(logger)
	uaLibrary, uaLibErr := NewUALibraryStore(cfg.DataDir, logger)
	if uaLibErr != nil {
		logger.Warnf("UA library unavailable: %v (UA management disabled; resident mode will not send identity)", uaLibErr)
	}
	identity.SetUALibrary(uaLibrary)
	auth, err := NewAuthManager(configStore, identity, logger)
	if err != nil {
		// StartApp may undo a restore and try again in this process.
		_ = idStore.Close()
		_ = logger.Close()
		return nil, err
	}
	upstream := NewUpstreamPool(cfg, logger)
	upstream.ids = idStore
	upstream.LoginAll()

	var userStore *UserStore
	var watchStore *WatchStore
	var hiddenLibraries *HiddenLibraryStore
	var upstreamActivity *UpstreamActivityStore
	var themeStore *ThemeStore
	var episodeInventory *episodeInventoryStore
	var clientPreferences *clientPreferencesStore
	var localMediaLists *localMediaListsStore
	if db := idStore.DB(); db != nil {
		us, err := NewUserStore(db, logger)
		if err != nil {
			logger.Warnf("UserStore init failed: %v (multi-user disabled)", err)
		} else {
			userStore = us
		}
		wst, err := NewWatchStore(db, logger)
		if err != nil {
			logger.Warnf("WatchStore init failed: %v (per-user watch history disabled)", err)
		} else {
			watchStore = wst
		}
		hls, err := NewHiddenLibraryStore(db, logger)
		if err != nil {
			logger.Warnf("HiddenLibraryStore init failed: %v (home library hiding disabled)", err)
		} else {
			hiddenLibraries = hls
		}
		as, err := NewUpstreamActivityStore(db)
		if err != nil {
			logger.Warnf("UpstreamActivityStore init failed: %v (upstream viewing statistics unavailable)", err)
		} else {
			upstreamActivity = as
		}
		// The shared episode inventory lives in the same database. A failure
		// disables the per-user unplayed count (it answers unknown), never the
		// rest of the application.
		inventory, err := newEpisodeInventoryStore(db, logger)
		if err != nil {
			logger.Warnf("EpisodeInventory init failed: %v (per-user unplayed counts disabled)", err)
		} else {
			episodeInventory = inventory
			inventory.stageBytes = profile.stageBytes
			inventory.timing = &upstream.loginRetryRegistryStore().timing
		}
		// The theme store shares the IDStore-owned SQLite handle and never
		// opens or closes it. A failure degrades /web to the builtin theme;
		// it must not take the rest of the application down.
		ts, err := NewThemeStore(cfg.DataDir, db)
		if err != nil {
			logger.Warnf("ThemeStore init failed: %v (/web custom themes disabled, builtin theme remains available)", err)
		} else {
			themeStore = ts
		}
		// Client preferences live in the same database. An existing deployment
		// only gains the extra table here. A failure disables the local
		// DisplayPreferences/UserSettings handlers with an explicit 503 instead
		// of silently dropping the client's saved layout.
		cps, err := newClientPreferencesStore(db, logger)
		if err != nil {
			logger.Warnf("ClientPreferencesStore init failed: %v (client DisplayPreferences/UserSettings persistence disabled)", err)
		} else {
			clientPreferences = cps
		}
		// Proxy-local playlists/collections live in the same database. An existing
		// deployment only gains the two tables here. A failure disables the whole
		// local list surface with explicit 503s instead of losing saved lists.
		lml, err := newLocalMediaListsStore(db, logger)
		if err != nil {
			logger.Warnf("LocalMediaLists init failed: %v (personal playlists and shared collections disabled)", err)
		} else {
			localMediaLists = lml
		}
	}

	// Created here, after every early return, so no error path can leak it: the
	// cancel funcs live for the whole App lifetime and Close uses them.
	uaJobsCtx, uaJobsCancel := context.WithCancel(context.Background())
	bgWorkCtx, bgWorkCancel := context.WithCancel(context.Background())
	evictCtx, evictCancel := context.WithCancel(context.Background())

	app := &App{
		metrics:              appMetrics{startedAt: time.Now()},
		restart:              restartControl{ch: make(chan struct{}, 1)},
		ConfigStore:          configStore,
		Logger:               logger,
		IDStore:              idStore,
		Identity:             identity,
		UALibrary:            uaLibrary,
		Auth:                 auth,
		Upstream:             upstream,
		UserStore:            userStore,
		WatchStore:           watchStore,
		HiddenLibraries:      hiddenLibraries,
		UpstreamActivity:     upstreamActivity,
		ThemeStore:           themeStore,
		ClientPreferences:    clientPreferences,
		LocalMediaLists:      localMediaLists,
		EpisodeInventory:     episodeInventory,
		activityTracker:      newUpstreamActivityTracker(),
		libraryCache:         newUpstreamLibraryCache(),
		PlaybackLimiter:      NewPlaybackLimiter(),
		StreamResources:      newStreamResourceStore(),
		PlaybackIdentities:   newPlaybackIdentityStore(),
		PlaybackCapabilities: newPlaybackCapabilityStore(),
		PlaybackHandoffs:     newPlaybackHandoffStore(),
		WatchRooms: newWatchRoomStore(systemWatchRoomClock{}, func() bool {
			return configStore.Snapshot().Playback.WatchPartyEnabled
		}),
		sessionEvents: newSessionEventTracker(),
		uaJobsCtx:     uaJobsCtx,
		uaJobsCancel:  uaJobsCancel,
		bgWorkCtx:     bgWorkCtx,
		bgWorkCancel:  bgWorkCancel,
		evictCtx:      evictCtx,
		evictCancel:   evictCancel,
	}
	app.initResourceLimits(profile)
	if app.Backup, err = newBackupService(app, cfg.DataDir); err != nil {
		logger.Warnf("Backup unavailable: %v", err)
	}
	// An explicit played/unplayed decision is one user action on one media item,
	// so the watch store must write it to every verified alias of that item.
	if watchStore != nil {
		watchStore.SetAliasResolver(idStore.AliasVirtualIDs)
	}
	// The progress owner decides per logical media item, not per published ID:
	// the verified alias family is an ownership fact, so the tracker resolves it
	// itself (under its commit lock) instead of the handlers passing one selected
	// ID (B-1, design §5.4).
	app.sessionEvents.identities = app.IDStore
	// The refresh queue is App-owned: it never outlives Close and never triggers a
	// login or a reconnect.
	if episodeInventory != nil {
		app.episodeRefresher = newEpisodeInventoryRefresher(app)
	}
	// Initialize per-server activity scopes from the current configuration. A
	// failure is logged inside and never blocks startup or playback.
	app.ensureUpstreamActivityScopes()
	app.recoverUpstreamDeletions()
	// Converge local list member references that outlived their ID mappings (a
	// crash between a permanent upstream removal and its cleanup). A temporary
	// offline server keeps its mappings and is never pruned.
	if err := app.reconcileLocalMediaListReferences(); err != nil && logger != nil {
		logger.Warnf("LocalMediaLists reference reconciliation failed: %v (retried on next start)", err)
	}
	return app, nil
}

// logTimeoutNotice warns when the per-operation timeouts are tighter than the API
// timeout. Those settings used to be ignored, so after an upgrade an upstream that
// logs in slowly can start failing with nothing else looking wrong.
func logTimeoutNotice(logger *Logger, timeouts TimeoutsConfig) {
	if logger == nil || (timeouts.Login >= timeouts.API && timeouts.HealthCheck >= timeouts.API) {
		return
	}
	logger.Infof("Timeouts are now enforced: login=%dms, healthCheck=%dms, api=%dms; "+
		"raise timeouts.login/healthCheck in the admin panel if an upstream connects slowly",
		timeouts.Login, timeouts.HealthCheck, timeouts.API)
}

func (a *App) Close() error {
	a.closeOnce.Do(func() {
		a.closeErr = a.closeAll()
	})
	return a.closeErr
}

// closeAll performs the ordered teardown once; Close makes it idempotent.
func (a *App) closeAll() error {
	var closeErr error
	if a.listener != nil {
		_ = a.listener.Close() // already closed when Run has served on it
	}
	// A running backup reads the database: end it first.
	a.Backup.close()
	// Cancel targeted login jobs first and wait for them: they hold client
	// references and must not outlive the pool's health checks.
	if a.uaJobsCancel != nil {
		a.uaJobsCancel()
		a.uaJobsWG.Wait()
	}
	// Stop accepting new background work and wait for the detached drains. The
	// eviction context was created with the App, so this is safe whether or not
	// Run ever started its goroutine (a zero WaitGroup returns immediately).
	if a.evictCancel != nil {
		a.evictCancel()
	}
	a.evictWG.Wait()
	if a.bgWorkCancel != nil {
		a.bgWorkCancel()
	}
	a.bgWorkWG.Wait()
	// Close every watch party first: their SSE handlers end here, before the
	// auth/user stores they re-check on a timer go away.
	if a.WatchRooms != nil {
		a.WatchRooms.Close()
	}
	if a.Upstream != nil {
		a.Upstream.stopHealthChecks()
	}
	// Inventory refresh tasks write to the shared connection: cancel them and wait
	// before the database is taken away, so none can write into a closed handle.
	if a.episodeRefresher != nil {
		a.episodeRefresher.close()
	}
	// The theme store shares the IDStore-owned connection; stop it before the
	// connection goes away. It never closes the database itself.
	if a.ThemeStore != nil {
		if err := a.ThemeStore.CloseSafety(); err != nil {
			if a.Logger != nil {
				a.Logger.Warnf("theme store close: %v", err)
			}
			if closeErr == nil {
				closeErr = err
			}
		}
	}
	// Stores come off the shared SQLite connection: it is closed under its
	// exclusive lock (closeSQLite), so no reader or writer can be mid-statement.
	// A close failure means the handle (and possibly WAL checkpointing) did not
	// finish; it is returned to the caller instead of being reported as success.
	if a.IDStore != nil {
		if err := a.IDStore.Close(); err != nil {
			if a.Logger != nil {
				a.Logger.Warnf("ID store close: %v", err)
			}
			if closeErr == nil {
				closeErr = err
			}
		}
	}
	if a.Logger != nil {
		if err := a.Logger.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

// shutdownDrainTimeout bounds how long the graceful drain waits for in-flight
// requests before the server is force-closed (S8).
const shutdownDrainTimeout = 10 * time.Second

// serveHTTPWithShutdown serves until the shutdown signal arrives or the
// listener fails, and returns only after the drain is complete, so the caller
// cannot tear down shared stores while handlers are still in flight. When the
// drain deadline expires, the base context is cancelled and the remaining
// connections are force-closed; long-lived streaming handlers end with it.
func serveHTTPWithShutdown(
	server *http.Server,
	shutdownCh chan os.Signal,
	lifecycle chan struct{},
	baseCancel context.CancelFunc,
	drainTimeout time.Duration,
	onShutdownRequest func(),
	logger *Logger,
	listener net.Listener, // nil: opened here from server.Addr
) error {
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-shutdownCh:
		case <-lifecycle:
		}
		if logger != nil {
			logger.Infof("Shutdown signal received, draining connections...")
		}
		onShutdownRequest()
		ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			if logger != nil {
				logger.Warnf("Graceful drain expired (%v), closing remaining connections", err)
			}
			if baseCancel != nil {
				baseCancel()
			}
			_ = server.Close()
		}
	}()
	var err error
	if listener != nil {
		err = server.Serve(listener)
	} else {
		err = server.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		// The Shutdown goroutine signalled the close: Run returns only after
		// the drain (or the forced close) is finished.
		<-shutdownDone
		return nil
	}
	// The listener failed before anything was served. Release the waiting
	// goroutine and let its cleanup finish before reporting the error.
	close(lifecycle)
	<-shutdownDone
	return err
}

func (a *App) listenAddr() string {
	return ":" + intToString(a.ConfigStore.Snapshot().Server.Port)
}

func (a *App) Run() error {
	cfg := a.ConfigStore.Snapshot()
	// The base request context: a drain expiry cancels it, ending in-flight
	// handlers before the shared SQLite handle is taken away (S8).
	handlerCtx, handlerCancel := context.WithCancel(context.Background())
	defer handlerCancel()
	server := &http.Server{
		Addr:              a.listenAddr(),
		Handler:           a.Handler(),
		BaseContext:       func(net.Listener) context.Context { return handlerCtx },
		ReadHeaderTimeout: 10 * time.Second,
		// bodyLimitMiddleware caps a request body at 2 MB but not the time it may take to
		// arrive, and an idle connection used to be held forever. WriteTimeout stays unset
		// on purpose: the streaming endpoints write for as long as playback lasts.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	// Start periodic stream URL eviction, tracked on the App so Close stops it.
	// The context itself is created with the App; Run only starts the goroutine.
	a.evictWG.Add(1)
	go func() {
		defer a.evictWG.Done()
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-a.evictCtx.Done():
				return
			case <-ticker.C:
				a.IDStore.evictExpiredStreamState()
				// SessionId/PlaySessionId mappings are minted per play attempt and
				// never resolved again, so without this the table only grows.
				if removed, err := a.IDStore.CleanupSessionMappings(0); err != nil {
					a.Logger.Warnf("ID store: session mapping cleanup failed: %v", err)
				} else if removed > 0 {
					a.Logger.Infof("ID store: reclaimed %d stale session mapping(s)", removed)
				}
				a.loginLimiter.cleanup()
				if a.PlaybackLimiter != nil {
					// Cleanup uses the limiter's full liveness predicate (live
					// claim, carried heartbeat of a pending takeover, pending
					// reservation deadline), so a sweep cannot drop a unit that
					// the capacity count still counts.
					a.PlaybackLimiter.Cleanup()
				}
				a.reclaimPlaybackHandoffs()
				a.retryUpstreamDeletions()
				// Image-owner hints are an optimisation table; keep it bounded so a
				// long-lived deployment with many ephemeral virtual ids does not grow
				// it without limit (review 08/P3-03).
				if pruned, err := a.IDStore.PruneImageSources(time.Now(), imageSourceTTL, a.limits().images); err != nil {
					a.Logger.Warnf("ID store: image source hint pruning failed: %v", err)
				} else if pruned > 0 {
					a.Logger.Debugf("ID store: pruned %d expired image source hint(s)", pruned)
				}
			}
		}
	}()

	a.Backup.runSchedule()

	// Graceful shutdown on SIGINT/SIGTERM or a restart from the admin panel.
	shutdownCh, finish := a.watchShutdown()

	a.Logger.Infof("Go Emby-in-One listening on port %d", cfg.Server.Port)
	lifecycle := make(chan struct{})
	err := serveHTTPWithShutdown(server, shutdownCh, lifecycle, handlerCancel, shutdownDrainTimeout, func() {
		if a.evictCancel != nil {
			a.evictCancel()
		}
		a.Upstream.stopHealthChecks()
	}, a.Logger, a.listener)
	finish(err == nil)
	return err
}
