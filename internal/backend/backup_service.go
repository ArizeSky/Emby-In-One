package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	backupWorkDirName   = "backup-work"
	backupUploadRetries = 3
	backupAutoRetries   = 3
	backupAutoRetryWait = time.Hour
	backupSaveRetryWait = 10 * time.Minute
	backupStartupDelay  = 2 * time.Minute
	backupScheduleTick  = 30 * time.Second
)

var (
	errBackupBusy     = errors.New("已有备份或恢复任务正在进行，请稍后再试")
	errBackupNoTarget = errors.New("没有启用任何保存位置")
)

// backupService owns backups and the preparation of a restore. At most one job
// runs at a time; Close cancels it and waits, before the database goes away.
type backupService struct {
	app     *App
	store   *backupStore
	dataDir string
	workDir string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	job     *backupJob
	upload  *backupUpload
	staged  *stagedBackup
	tickets map[string]backupTicket

	retryWait func(attempt int) time.Duration // between uploads of one run
	holdUntil time.Time                       // no scheduled run before, after its state could not be saved
}

type backupJob struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"` // backup, prepare, apply
	Phase      string    `json:"phase"`
	Running    bool      `json:"running"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
	Error      string    `json:"error,omitempty"`
	// NeedPassword tells the panel to ask for the backup password.
	NeedPassword bool `json:"needPassword,omitempty"`
}

func newBackupService(a *App, dataDir string) (*backupService, error) {
	store, err := openBackupStore(dataDir)
	if err != nil {
		return nil, err
	}
	workDir := filepath.Join(dataDir, backupWorkDirName)
	// Whatever an earlier process left here was never finished.
	if err := os.RemoveAll(workDir); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &backupService{
		app: a, store: store, dataDir: dataDir, workDir: workDir, ctx: ctx, cancel: cancel,
		tickets: map[string]backupTicket{},
		retryWait: func(attempt int) time.Duration {
			return a.Upstream.loginRetryRegistryStore().timing.delay(time.Duration(attempt*attempt) * 10 * time.Second)
		},
	}, nil
}

func (s *backupService) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	_ = os.RemoveAll(s.workDir)
}

// start runs fn as the single background job and returns the job's id.
func (s *backupService) start(kind string, fn func(ctx context.Context) error) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errors.New("服务正在关闭")
	}
	if s.job != nil && s.job.Running {
		return "", errBackupBusy
	}
	if err := s.checkPending(kind); err != nil {
		return "", err
	}
	job := &backupJob{ID: randomHex(8), Kind: kind, Running: true, StartedAt: time.Now()}
	s.job = job
	s.wg.Go(func() {
		err := fn(s.ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		job.Running, job.Phase, job.FinishedAt = false, "", time.Now()
		if err != nil {
			job.Error = err.Error()
			job.NeedPassword = errors.Is(err, errBackupNeedsPassword) || errors.Is(err, errBackupPassword)
			s.app.Logger.Warnf("Backup job %s failed: %v", kind, err)
		}
	})
	return job.ID, nil
}

func (s *backupService) phase(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != nil {
		s.job.Phase = text
	}
}

// tempDir returns a new private directory below the work directory.
func (s *backupService) tempDir(pattern string) (string, error) {
	if err := os.MkdirAll(s.workDir, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(s.workDir, pattern)
}

// --- targets -----------------------------------------------------------------

func (s *backupService) localDir(settings backupSettings) string {
	if settings.Local.Dir != "" {
		return settings.Local.Dir
	}
	return filepath.Join(s.dataDir, "backups")
}

func enabledBackupTargets(settings backupSettings) []string {
	var targets []string
	if settings.Local.Enabled {
		targets = append(targets, backupTargetLocal)
	}
	if settings.S3.Enabled {
		targets = append(targets, backupTargetS3)
	}
	if settings.WebDAV.Enabled {
		targets = append(targets, backupTargetWebDAV)
	}
	return targets
}

func (s *backupService) target(settings backupSettings, name string) (backupTarget, error) {
	proxyID := ""
	switch name {
	case backupTargetLocal:
		dir := s.localDir(settings)
		if err := checkBackupDir(s.dataDir, dir); err != nil {
			return nil, err
		}
		return localBackupTarget{dir}, nil
	case backupTargetS3:
		if err := validateBackupS3(settings.S3); err != nil {
			return nil, err
		}
		proxyID = settings.S3.ProxyID
	case backupTargetWebDAV:
		if err := validateBackupWebDAV(settings.WebDAV); err != nil {
			return nil, err
		}
		proxyID = settings.WebDAV.ProxyID
	default:
		return nil, errors.New("未知的保存位置")
	}
	var proxy *ProxyConfig
	if proxyID != "" {
		if proxy = findProxy(s.app.ConfigStore.Snapshot().Proxies, proxyID); proxy == nil {
			return nil, errors.New("所选网络代理已不存在")
		}
	}
	client, err := newBackupHTTP(proxy)
	if err != nil {
		return nil, err
	}
	if name == backupTargetS3 {
		return newS3BackupTarget(settings.S3, client)
	}
	return newWebDAVBackupTarget(settings.WebDAV, client)
}

// --- creating ----------------------------------------------------------------

// run creates one archive, stores it in the targets and records each result.
// It returns the targets that failed. The caller chose the targets from settings,
// so both must be the same version: encryption may have been switched off since.
func (s *backupService) run(ctx context.Context, settings backupSettings, kind string, targets []string) (failed []string, err error) {
	if len(targets) == 0 {
		return nil, errBackupNoTarget
	}
	started := time.Now()
	record := func(target string, result backupResult) {
		result.At = started
		if saveErr := s.store.updateState(func(state *backupState) { state.Results[target] = result }); saveErr != nil {
			s.app.Logger.Warnf("Backup result could not be saved: %v", saveErr)
		}
	}

	s.phase("正在打包数据")
	dir, err := s.tempDir("run-")
	if err == nil {
		defer os.RemoveAll(dir)
	}
	name := backupName(s.app.ConfigStore.Snapshot().Server.ID, kind, started, settings.Key != nil)
	archive := filepath.Join(dir, name)
	if err == nil {
		err = s.app.writeBackupArchive(ctx, archive, dir, started, settings.Key)
	}
	var file *os.File
	if err == nil {
		file, err = os.Open(archive)
	}
	if err != nil {
		for _, target := range targets {
			record(target, backupResult{Error: err.Error()})
		}
		return targets, err
	}
	defer file.Close()
	size, sum, err := fileDigest(ctx, file)
	if err != nil {
		return targets, err
	}

	var problems []error
	for _, name := range targets {
		s.phase("正在保存到" + backupTargetLabel(name))
		if err := s.storeIn(ctx, settings, name, archive, file, size, sum, kind); err != nil {
			failed = append(failed, name)
			problems = append(problems, fmt.Errorf("%s：%w", backupTargetLabel(name), err))
			record(name, backupResult{Name: filepath.Base(archive), Error: err.Error()})
			continue
		}
		record(name, backupResult{OK: true, Name: filepath.Base(archive), Size: size})
		s.app.Logger.Infof("Backup %s stored in %s (%d bytes)", filepath.Base(archive), name, size)
	}
	return failed, joinBackupErrors(problems)
}

func joinBackupErrors(problems []error) error {
	if len(problems) == 0 {
		return nil
	}
	texts := make([]string, len(problems))
	for i, err := range problems {
		texts[i] = err.Error()
	}
	return errors.New(strings.Join(texts, "；"))
}

func backupTargetLabel(name string) string {
	switch name {
	case backupTargetLocal:
		return "本机目录"
	case backupTargetS3:
		return " S3"
	}
	return " WebDAV"
}

func fileDigest(ctx context.Context, file *os.File) (int64, string, error) {
	digest := sha256.New()
	size, err := io.Copy(digest, contextReader{ctx, file})
	return size, hex.EncodeToString(digest.Sum(nil)), err
}

// storeIn uploads to one target with retries, confirms the stored size and then
// removes scheduled backups beyond the configured number.
func (s *backupService) storeIn(ctx context.Context, settings backupSettings, targetName, archive string, file *os.File, size int64, sum, kind string) error {
	name := filepath.Base(archive)
	if info, _ := parseBackupName(name); targetName != backupTargetLocal && !info.Encrypted {
		return errors.New("未加密的备份不能上传到远程存储")
	}
	target, err := s.target(settings, targetName)
	if err != nil {
		return err
	}
	var entries []backupEntry
	for attempt := 1; ; attempt++ {
		if err = target.Put(ctx, name, file, size, sum); err == nil {
			if entries, err = target.List(ctx); err == nil {
				err = confirmStoredBackup(ctx, target, entries, name, size, sum)
			}
		}
		if err == nil || ctx.Err() != nil || attempt == backupUploadRetries || targetName == backupTargetLocal {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.retryWait(attempt)):
		}
	}
	if err != nil {
		return err
	}
	if kind != backupKindAuto {
		return nil
	}
	for _, old := range expiredBackups(entries, name, settings.Keep) {
		if err := target.Delete(ctx, old); err != nil {
			s.app.Logger.Warnf("Old backup %s could not be removed from %s: %v", old, targetName, err)
		}
	}
	return nil
}

// confirmStoredBackup checks the stored size. Where the server does not tell it,
// the file is read back: old backups are only removed after this.
func confirmStoredBackup(ctx context.Context, target backupTarget, entries []backupEntry, name string, size int64, sum string) error {
	for _, entry := range entries {
		if entry.Name == name {
			if entry.Size < 0 {
				return confirmReadable(ctx, target, name, size, sum)
			}
			if entry.Size != size {
				return errors.New("保存后的文件大小不一致")
			}
			return nil
		}
	}
	return errors.New("保存后在目录中找不到该文件")
}

// expiredBackups picks the scheduled backups of this installation beyond the
// newest keep. Manual ones, those made before a restore and those of other
// installations in the same place are never removed automatically.
func expiredBackups(entries []backupEntry, current string, keep int) []string {
	own, _ := parseBackupName(current)
	var names []string
	for _, entry := range entries {
		if entry.Name == current {
			continue // never removed, even when the clock was set back
		}
		if info, ok := parseBackupName(entry.Name); ok && info.Kind == backupKindAuto && info.Instance == own.Instance {
			names = append(names, entry.Name)
		}
	}
	// Same prefix, then the UTC time: the name order is the time order.
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names[min(len(names), max(keep-1, 0)):]
}

// --- schedule ----------------------------------------------------------------

// runSchedule checks for a due backup until ctx ends. The start is delayed so a
// missed run does not compete with the first page loads after a restart.
func (s *backupService) runSchedule() {
	if s == nil {
		return
	}
	s.wg.Go(func() {
		timer := time.NewTimer(backupStartupDelay)
		defer timer.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-timer.C:
				s.runIfDue(time.Now())
				timer.Reset(backupScheduleTick)
			}
		}
	})
}

func (s *backupService) runIfDue(now time.Time) {
	settings, state := s.store.settings(), s.store.state()
	if !settings.Schedule.Enabled {
		return
	}
	targets := enabledBackupTargets(settings)
	retry := false
	due := nextBackupRun(settings.Schedule, state.LastAuto, time.Local)
	if due.IsZero() || now.Before(due) {
		if state.RetryAt.IsZero() || now.Before(state.RetryAt) {
			return
		}
		retry = true
		targets = slices.DeleteFunc(targets, func(name string) bool { return !slices.Contains(state.RetryTargets, name) })
	}
	// The slot is recorded, not the time of the run: a 23:55 backup caught up
	// after midnight must not count as the next day's. Of several missed slots
	// only the last one is caught up.
	for next := due; !retry && !next.After(now); next = nextBackupRun(settings.Schedule, due, time.Local) {
		due = next
	}
	s.mu.Lock()
	held := now.Before(s.holdUntil)
	s.mu.Unlock()
	if held {
		return
	}
	// errBackupBusy leaves the state untouched, so the next tick tries again.
	_, _ = s.start("backup", func(ctx context.Context) error {
		count := 0
		if retry {
			count = state.RetryCount
		}
		// Recorded before the work: a crash in the middle must not turn into a
		// backup on every start. When it cannot be recorded the run stays due.
		if err := s.store.commitState(func(st *backupState) {
			if !retry {
				st.LastAuto = due
			}
			st.RetryAt, st.RetryTargets, st.RetryCount = time.Time{}, nil, 0
		}); err != nil {
			s.mu.Lock()
			s.holdUntil = now.Add(backupSaveRetryWait)
			s.mu.Unlock()
			return fmt.Errorf("无法保存备份状态，稍后重试：%w", err)
		}
		if len(targets) == 0 {
			return nil
		}
		failed, err := s.run(ctx, settings, backupKindAuto, targets)
		// Includes a run cut short by a normal shutdown.
		if len(failed) > 0 && count < backupAutoRetries {
			_ = s.store.updateState(func(st *backupState) {
				st.RetryAt, st.RetryTargets, st.RetryCount = time.Now().Add(backupAutoRetryWait), failed, count+1
			})
		}
		return err
	})
}
