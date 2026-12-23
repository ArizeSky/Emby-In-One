package backend

import (
	"errors"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
)

// restartControl lets an administrator restart the process from the panel. The
// program restarts itself in place after its normal shutdown: a clean exit would
// not be picked up by a unit with Restart=on-failure, or when nothing supervises
// the process at all.
type restartControl struct {
	ch        chan struct{}
	running   atomic.Bool // Run is serving, so a request can be honoured
	requested atomic.Bool
	// signals stays registered from Run until RestartRequested decides, so a
	// stop signal during App.Close is neither lost nor able to cut Close short.
	// (As PID 1 in a container the default action would be to ignore it.)
	signals   chan os.Signal
	confirmed bool // the shutdown was caused by the request alone
}

// restartExecutable returns the program to start again. After an upgrade that
// replaced the file, this is the new version.
func restartExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || (restartSupported && info.Mode().Perm()&0o111 == 0) {
		return "", errors.New(path + " is not an executable file")
	}
	return path, nil
}

func (a *App) canRestart() bool {
	if !restartSupported || !a.restart.running.Load() {
		return false
	}
	_, err := restartExecutable()
	return err == nil
}

// handleAdminRestart answers before the shutdown begins to drain: the server
// waits for this handler like for any other request.
func (a *App) handleAdminRestart(w http.ResponseWriter, r *http.Request) {
	if !a.canRestart() {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "当前环境不支持自动重启，请手动重启"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"success": true})
	a.requestRestart("from the admin panel")
}

func (a *App) requestRestart(reason string) {
	if a.restart.requested.CompareAndSwap(false, true) {
		a.Logger.Infof("Restart requested %s", reason)
		a.restart.ch <- struct{}{}
	}
}

// watchShutdown merges stop signals and a panel restart into the channel the
// HTTP server waits on. finish must run once the server is down. A stop signal
// always wins, also when it arrives while a restart is draining or closing.
func (a *App) watchShutdown() (stop chan os.Signal, finish func(clean bool)) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	stop = make(chan os.Signal, 1)
	done := make(chan struct{})
	var signalled atomic.Bool
	a.restart.running.Store(true)
	go func() {
		select {
		case sig := <-signals:
			signalled.Store(true)
			stop <- sig
		case <-a.restart.ch:
			stop <- os.Interrupt
		case <-done:
		}
	}()
	return stop, func(clean bool) {
		a.restart.running.Store(false)
		close(done)
		a.restart.confirmed = clean && a.restart.requested.Load() && !signalled.Load()
		if a.restart.confirmed {
			a.restart.signals = signals
			return
		}
		signal.Stop(signals)
	}
}

// RestartRequested reports that the caller should now call RestartProcess. Ask
// only after Run and Close returned: a stop signal up to this point cancels the
// restart.
func (a *App) RestartRequested() bool {
	return a.restart.confirmed && len(a.restart.signals) == 0
}

// RestartProcess replaces the current process with a fresh start of the program,
// with the same arguments, environment, working directory and process ID. It
// returns only on failure.
func RestartProcess() error {
	path, err := restartExecutable()
	if err != nil {
		return err
	}
	return execProcess(path, os.Args, os.Environ())
}
