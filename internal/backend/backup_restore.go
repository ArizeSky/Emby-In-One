package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A restore replaces files that are open while the program runs, so it happens
// at the next start: the checked files wait in restore/staged, StartApp swaps
// them in before anything is opened, and swaps the old ones back when the
// program cannot start with them. restore/state.json makes every step
// recoverable after a crash or power loss.
const (
	restoreDirName  = "restore"
	restoreStaged   = "staged"
	restorePrevious = "previous"
	restoreStateDoc = "state.json"

	restorePending  = "pending"
	restoreApplying = "applying" // files are being moved
	restoreApplied  = "applied"  // moved, first start not finished
	restoreDone     = "done"
	restoreFailed   = "failed"
)

type restoreState struct {
	Phase string `json:"phase"`
	// Had lists the live files at the time of the swap. Undoing it removes
	// only what the restore itself brought in.
	Had []string `json:"had,omitempty"`
	// Files lists what waits in restore/staged; without all of it nothing is swapped.
	Files   []string     `json:"files,omitempty"`
	Digests []backupFile `json:"digests,omitempty"`
	// KeepPrevious keeps the replaced files: the command line makes no backup first.
	KeepPrevious bool      `json:"keepPrevious,omitempty"`
	BackupAt     time.Time `json:"backupAt"`
	At           time.Time `json:"at"`
	Message      string    `json:"message,omitempty"`
}

// restoreItems are swapped inside the data directory. The journal files belong
// to the old database and must leave together with it.
var restoreItems = append([]string{backupDatabaseName, backupDatabaseName + "-wal", backupDatabaseName + "-shm", backupDatabaseName + "-journal", ThemeStoreDirName}, backupDataFiles...)

type restoreArea struct{ dataDir, configPath string }

func (r restoreArea) root() string { return filepath.Join(r.dataDir, restoreDirName) }
func (r restoreArea) path(parts ...string) string {
	return filepath.Join(append([]string{r.root()}, parts...)...)
}

func (r restoreArea) load() (*restoreState, error) {
	raw, err := os.ReadFile(r.path(restoreStateDoc))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state := &restoreState{}
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, fmt.Errorf("%s: %w", r.path(restoreStateDoc), err)
	}
	return state, nil
}

func (r restoreArea) save(state *restoreState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(r.path(restoreStateDoc), raw, PrivateFileMode())
}

// schedule moves checked files into place for the next start. What belongs to
// this machine stays: the port, and where its data lives.
func (r restoreArea) schedule(stagedDir string, manifest *backupManifest, current Config, keepPrevious bool) error {
	raw, err := os.ReadFile(filepath.Join(stagedDir, backupConfigName))
	if err != nil {
		return err
	}
	cfg, err := parseConfigYAML(string(raw))
	if err != nil {
		return err
	}
	// Only a full load folds streamingUrl into the list that is written back.
	for i := range cfg.Upstream {
		normalizeStreamingURLs(&cfg.Upstream[i])
	}
	cfg.Server.Port = current.Server.Port
	cfg.DataDir, cfg.dataDirSetting = current.DataDir, current.dataDirSetting
	config := []byte(renderConfigYAML(cfg))
	digests := slices.Clone(manifest.Files)
	for i, file := range digests {
		if file.Name == backupConfigName {
			if fmt.Sprintf("%x", sha256.Sum256(raw)) != file.SHA256 {
				return errBackupCorrupt
			}
			digests[i] = backupFile{Name: backupConfigName, Size: int64(len(config)), SHA256: fmt.Sprintf("%x", sha256.Sum256(config))}
		}
	}
	if err := WriteFileAtomic(filepath.Join(stagedDir, backupConfigName), config, PrivateFileMode()); err != nil {
		return err
	}
	if err := r.cancel(); err != nil {
		return err
	}
	if err := os.MkdirAll(r.root(), 0o700); err != nil {
		return err
	}
	if err := os.Rename(stagedDir, r.path(restoreStaged)); err != nil {
		return err
	}
	syncParentDir(r.root())
	var files []string
	for _, name := range restoreItems {
		if _, err := os.Lstat(r.path(restoreStaged, name)); err == nil {
			files = append(files, name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return r.save(&restoreState{Phase: restorePending, Files: files, Digests: digests, KeepPrevious: keepPrevious, BackupAt: manifest.CreatedAt, At: time.Now()})
}

// cancel forgets a restore that has not started, and the result of the last one.
func (r restoreArea) cancel() error {
	if state, err := r.load(); err == nil && state != nil && (state.Phase == restoreApplying || state.Phase == restoreApplied) {
		return errors.New("恢复正在进行，无法取消")
	}
	// The state goes first: without it leftover files mean nothing.
	if err := os.Remove(r.path(restoreStateDoc)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(r.path(restoreStaged))
}

// begin swaps a pending restore in and reports whether it did. A swap that an
// earlier start did not complete is undone instead of tried again: that start
// may have failed because of the restored files.
func (r restoreArea) begin() (bool, error) {
	state, err := r.load()
	if err != nil || state == nil {
		return false, err
	}
	switch state.Phase {
	case restoreApplying, restoreApplied:
		return false, r.undo(state, "恢复过程被中断")
	case restorePending:
	default:
		return false, nil
	}
	if err := r.swap(state); err != nil {
		return false, r.undo(state, err.Error())
	}
	return true, nil
}

// Only files verified when unpacking may enter the live directory.
func (r restoreArea) verifyStaged(state *restoreState) error {
	if len(state.Digests) == 0 {
		return errors.New("旧版待恢复任务没有文件摘要，请重新选择备份")
	}
	dir := r.path(restoreStaged)
	remaining := make(map[string]backupFile, len(state.Digests))
	for _, file := range state.Digests {
		top, _, _ := strings.Cut(file.Name, "/")
		if file.Name != backupConfigName && !slices.Contains(state.Files, top) {
			return errBackupCorrupt
		}
		remaining[file.Name] = file
	}
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if entry.IsDir() && (name == "." || name == ThemeStoreDirName || strings.HasPrefix(name, ThemeStoreDirName+"/")) {
			return nil
		}
		expected, ok := remaining[name]
		if !ok || !entry.Type().IsRegular() || !backupEntryAllowed(name) {
			return errBackupCorrupt
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		size, sum, err := fileDigest(context.Background(), file)
		if err != nil {
			return err
		}
		if size != expected.Size || sum != expected.SHA256 {
			return errBackupCorrupt
		}
		delete(remaining, name)
		return nil
	}); err != nil {
		return err
	}
	if len(remaining) != 0 || !slices.Contains(state.Files, backupDatabaseName) {
		return errors.New("待恢复的文件不完整")
	}
	return checkExtractedBackup(dir)
}

func (r restoreArea) swap(state *restoreState) error {
	if err := r.verifyStaged(state); err != nil {
		return err
	}
	if err := os.RemoveAll(r.path(restorePrevious)); err != nil {
		return err
	}
	if err := os.MkdirAll(r.path(restorePrevious), 0o700); err != nil {
		return err
	}
	config, err := os.ReadFile(r.configPath)
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(r.path(restorePrevious, backupConfigName), config, PrivateFileMode()); err != nil {
		return err
	}
	staged, err := os.ReadFile(r.path(restoreStaged, backupConfigName))
	if err != nil {
		return err
	}
	state.Had = nil
	for _, name := range restoreItems {
		if _, err := os.Lstat(filepath.Join(r.dataDir, name)); err == nil {
			state.Had = append(state.Had, name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	state.Phase = restoreApplying
	if err := r.save(state); err != nil {
		return err
	}
	for _, name := range state.Had {
		if err := os.Rename(filepath.Join(r.dataDir, name), r.path(restorePrevious, name)); err != nil {
			return err
		}
	}
	for _, name := range restoreItems {
		if !slices.Contains(state.Files, name) {
			continue
		}
		if err := os.Rename(r.path(restoreStaged, name), filepath.Join(r.dataDir, name)); err != nil {
			return err
		}
	}
	if err := WriteFileAtomic(r.configPath, staged, PrivateFileMode()); err != nil {
		return err
	}
	syncParentDir(r.path(restorePrevious))
	syncParentDir(r.dataDir)
	state.Phase = restoreApplied
	return r.save(state)
}

// undo puts the replaced files back. It may run again after an interruption.
// Its error stops the start: half-swapped data must not be written to.
func (r restoreArea) undo(state *restoreState, reason string) error {
	fail := func(err error) error {
		return fmt.Errorf("恢复失败（%s），且未能还原原有数据：%w；原有文件保存在 %s", reason, err, r.path(restorePrevious))
	}
	swapped := state.Phase == restoreApplying || state.Phase == restoreApplied
	if swapped {
		for _, name := range restoreItems {
			live, previous := filepath.Join(r.dataDir, name), r.path(restorePrevious, name)
			_, err := os.Lstat(previous)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fail(err)
			}
			moved := err == nil
			if !moved && slices.Contains(state.Had, name) {
				continue // still, or again, in place
			}
			if err := os.RemoveAll(live); err != nil {
				return fail(err)
			}
			if moved {
				if err := os.Rename(previous, live); err != nil {
					return fail(err)
				}
			}
		}
		config, err := os.ReadFile(r.path(restorePrevious, backupConfigName))
		if err != nil {
			return fail(err)
		}
		// Where the config cannot be replaced (a single-file mount), the swap
		// failed at it and left it as it was. Writing it again would fail too and
		// keep the program from ever starting.
		if live, err := os.ReadFile(r.configPath); err != nil || !bytes.Equal(live, config) {
			if err := WriteFileAtomic(r.configPath, config, PrivateFileMode()); err != nil {
				return fail(err)
			}
		}
		syncParentDir(r.dataDir)
	}
	state.Phase, state.Message, state.At, state.Had = restoreFailed, reason, time.Now(), nil
	if err := r.save(state); err != nil {
		return fail(err)
	}
	if len(state.Digests) > 0 {
		_ = os.RemoveAll(r.path(restoreStaged))
	}
	if swapped {
		_ = os.RemoveAll(r.path(restorePrevious))
	}
	return nil
}

func (r restoreArea) finish() error {
	state, err := r.load()
	if err != nil {
		return err
	}
	if state == nil {
		return errors.New("restore state is missing")
	}
	state.Phase, state.At, state.Had = restoreDone, time.Now(), nil
	if err := r.save(state); err != nil {
		return err
	}
	_ = os.RemoveAll(r.path(restoreStaged))
	if !state.KeepPrevious {
		_ = os.RemoveAll(r.path(restorePrevious))
	}
	return nil
}

// detectRestoreArea reads just enough of the config to find the data directory.
func detectRestoreArea() (restoreArea, Config, error) {
	configPath := DetectConfigPath()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return restoreArea{}, Config{}, err
	}
	cfg, err := parseConfigYAML(string(raw))
	if err != nil {
		return restoreArea{}, Config{}, err
	}
	if cfg.DataDir == "" {
		cfg.DataDir = defaultDataDir()
	}
	return restoreArea{dataDir: cfg.DataDir, configPath: configPath}, *cfg, nil
}

// StartApp is NewApp for the real program: it first applies a pending restore
// and returns to the previous data when the program cannot start with it.
func StartApp() (*App, error) {
	area, _, err := detectRestoreArea()
	if err != nil {
		return NewApp() // reports the unreadable config itself
	}
	applied, err := area.begin()
	if err != nil {
		return nil, err
	}
	area.resetMappings(applied)
	app, err := NewApp()
	if !applied {
		return app, err
	}
	if err == nil && app.IDStore.DB() == nil {
		err = errors.New("恢复的数据库无法打开")
		_ = app.Close()
	}
	if err == nil {
		// Only a program that can be reached has started. Run serves on this listener.
		if app.listener, err = net.Listen("tcp", app.listenAddr()); err != nil {
			_ = app.Close()
		}
	}
	if err == nil {
		if finishErr := area.finish(); finishErr != nil {
			// The data is fine, but the next start would undo the restore.
			_ = app.Close()
			err = finishErr
		}
	}
	if err == nil {
		app.Logger.Infof("Backup restored")
		return app, nil
	}
	state, loadErr := area.load()
	if loadErr != nil || state == nil {
		return nil, errors.Join(err, loadErr)
	}
	if undoErr := area.undo(state, err.Error()); undoErr != nil {
		return nil, undoErr
	}
	if app, err = NewApp(); err == nil {
		app.Logger.Errorf("Backup restore failed and was undone: %s", state.Message)
	}
	return app, err
}

// ScheduleRestore checks a backup file and prepares it for the next start. It is
// the command-line way in when the admin panel cannot be reached.
func ScheduleRestore(archivePath string, password func() (string, error)) (createdAt time.Time, err error) {
	area, current, err := detectRestoreArea()
	if err != nil {
		return time.Time{}, err
	}
	if err := os.MkdirAll(area.root(), 0o700); err != nil {
		return time.Time{}, err
	}
	dir, err := os.MkdirTemp(area.root(), "cli-")
	if err != nil {
		return time.Time{}, err
	}
	defer os.RemoveAll(dir)
	manifest, _, err := unpackBackupFile(archivePath, dir, "", nil)
	if errors.Is(err, errBackupNeedsPassword) {
		secret, askErr := password()
		if askErr != nil {
			return time.Time{}, askErr
		}
		manifest, _, err = unpackBackupFile(archivePath, dir, secret, nil)
	}
	if err != nil {
		return time.Time{}, err
	}
	if err := area.schedule(dir, manifest, current, true); err != nil {
		return time.Time{}, err
	}
	// Run as root, this must not leave files the service user cannot move.
	err = filepath.WalkDir(area.root(), func(name string, _ fs.DirEntry, err error) error {
		if err == nil {
			preserveOwner(name, area.dataDir)
		}
		return err
	})
	return manifest.CreatedAt, err
}
