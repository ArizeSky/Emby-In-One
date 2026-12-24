package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// backupSettings lives in <dataDir>/backup.json rather than in config.yaml: it
// belongs to this machine and is deliberately not part of a backup.
type backupSettings struct {
	Version  string               `json:"version"`
	Schedule backupSchedule       `json:"schedule"`
	Keep     int                  `json:"keep"`
	Key      *backupKey           `json:"key,omitempty"` // nil: not encrypted
	Local    backupLocalSettings  `json:"local"`
	S3       backupS3Settings     `json:"s3"`
	WebDAV   backupWebDAVSettings `json:"webdav"`
}

type backupSchedule struct {
	Enabled   bool   `json:"enabled"`
	EveryDays int    `json:"everyDays"`
	Time      string `json:"time"` // HH:MM in the server's time zone
	// Since is when the schedule was switched on or changed; the first run follows it.
	Since time.Time `json:"since,omitzero"`
}

type backupLocalSettings struct {
	Enabled bool   `json:"enabled"`
	Dir     string `json:"dir"` // "" is <dataDir>/backups
}

type backupS3Settings struct {
	Enabled         bool   `json:"enabled"`
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	PathStyle       bool   `json:"pathStyle"`
	ProxyID         string `json:"proxyId"`
}

type backupWebDAVSettings struct {
	Enabled  bool   `json:"enabled"`
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
	ProxyID  string `json:"proxyId"`
}

type backupResult struct {
	At    time.Time `json:"at"`
	OK    bool      `json:"ok"`
	Name  string    `json:"name,omitempty"`
	Size  int64     `json:"size,omitempty"`
	Error string    `json:"error,omitempty"`
}

type backupState struct {
	LastAuto time.Time               `json:"lastAuto,omitzero"`
	Results  map[string]backupResult `json:"results,omitempty"`
	// A scheduled run that failed for some targets is repeated for those only.
	RetryAt      time.Time `json:"retryAt,omitzero"`
	RetryTargets []string  `json:"retryTargets,omitempty"`
	RetryCount   int       `json:"retryCount,omitempty"`
}

type backupStore struct {
	mu   sync.Mutex
	path string
	data struct {
		Settings backupSettings `json:"settings"`
		State    backupState    `json:"state"`
	}
}

func defaultBackupSettings() backupSettings {
	return backupSettings{
		Schedule: backupSchedule{EveryDays: 1, Time: "04:00"},
		Keep:     7, Local: backupLocalSettings{Enabled: true},
	}
}

func openBackupStore(dataDir string) (*backupStore, error) {
	s := &backupStore{path: filepath.Join(dataDir, "backup.json")}
	s.data.Settings = defaultBackupSettings()
	s.data.Settings.Version = randomHex(16)
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return s, nil
}

func (s *backupStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, raw, PrivateFileMode())
}

func (s *backupStore) settings() backupSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Settings
}

func (s *backupStore) state() backupState {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.data.State
	state.Results = map[string]backupResult{}
	for target, result := range s.data.State.Results {
		state.Results[target] = result
	}
	return state
}

func (s *backupStore) setSettings(next backupSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.data.Settings
	next.Version = randomHex(16)
	s.data.Settings = next
	previousState := s.data.State
	if !next.Schedule.Enabled {
		// A repeat left over from now must not run when the schedule returns.
		s.data.State.RetryAt, s.data.State.RetryTargets, s.data.State.RetryCount = time.Time{}, nil, 0
	}
	if err := s.saveLocked(); err != nil {
		s.data.Settings, s.data.State = previous, previousState
		return err
	}
	return nil
}

// updateState keeps the change in memory even when it cannot be saved: a full
// disk must not hide the failed backup it caused.
func (s *backupStore) updateState(change func(*backupState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.State.Results == nil {
		s.data.State.Results = map[string]backupResult{}
	}
	change(&s.data.State)
	return s.saveLocked()
}

// commitState makes the change only when it can also be saved. It must not
// touch the results.
func (s *backupStore) commitState(change func(*backupState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.data.State
	change(&s.data.State)
	if err := s.saveLocked(); err != nil {
		s.data.State = previous
		return err
	}
	return nil
}

// checkBackupDir refuses the directories the program itself empties or replaces:
// backups kept there would be deleted, or packed into the next backup.
func checkBackupDir(dataDir, dir string) error {
	resolved := resolveBackupPath(dir)
	for _, name := range []string{backupWorkDirName, restoreDirName, ThemeStoreDirName} {
		rel, err := filepath.Rel(resolveBackupPath(filepath.Join(dataDir, name)), resolved)
		if err == nil && filepath.IsLocal(rel) {
			return fmt.Errorf("本机备份目录不能位于程序自用的 %s 目录中", name)
		}
	}
	return nil
}

// resolveBackupPath follows the symbolic links of the part that exists.
func resolveBackupPath(name string) string {
	if abs, err := filepath.Abs(name); err == nil {
		name = abs
	}
	rest := ""
	for current := name; ; {
		if real, err := filepath.EvalSymlinks(current); err == nil {
			name = filepath.Join(real, rest)
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current, rest = parent, filepath.Join(filepath.Base(current), rest)
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		name = strings.ToLower(name)
	}
	return name
}

// --- changes from the panel --------------------------------------------------

type backupSettingsInput struct {
	Version    string         `json:"version"`
	Schedule   backupSchedule `json:"schedule"`
	Keep       int            `json:"keep"`
	Encryption struct {
		Enabled  bool   `json:"enabled"`
		Password string `json:"password"`
	} `json:"encryption"`
	Local           backupLocalSettings  `json:"local"`
	S3              backupS3Settings     `json:"s3"`
	WebDAV          backupWebDAVSettings `json:"webdav"`
	CurrentPassword string               `json:"currentPassword"`
}

const minBackupPassword = 8

var backupTimePattern = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// mergeBackupSettings validates input. An empty secret keeps the stored one.
func mergeBackupSettings(old backupSettings, in backupSettingsInput, now time.Time) (backupSettings, error) {
	next := backupSettings{Schedule: in.Schedule, Keep: in.Keep, Local: in.Local}
	if in.Schedule.EveryDays < 1 || in.Schedule.EveryDays > 30 {
		return old, errors.New("备份间隔必须是 1 到 30 天")
	}
	if !backupTimePattern.MatchString(in.Schedule.Time) {
		return old, errors.New("备份时间格式应为 HH:MM")
	}
	if in.Keep < 1 || in.Keep > 365 {
		return old, errors.New("保留份数必须是 1 到 365")
	}
	next.Schedule.Since = old.Schedule.Since
	// Any change counts from now on, or a new time or a shorter interval would
	// make a backup due at once.
	if s := next.Schedule; s.Enabled && (!old.Schedule.Enabled || s.Time != old.Schedule.Time || s.EveryDays != old.Schedule.EveryDays) {
		next.Schedule.Since = now
	}
	next.Local.Dir = strings.TrimSpace(in.Local.Dir)
	if next.Local.Dir != "" && !filepath.IsAbs(next.Local.Dir) {
		return old, errors.New("本机备份目录必须是绝对路径")
	}

	var err error
	if in.Encryption.Enabled {
		switch {
		case in.Encryption.Password == "" && old.Key != nil:
			next.Key = old.Key
		case len(in.Encryption.Password) < minBackupPassword:
			return old, fmt.Errorf("备份密码至少 %d 个字符", minBackupPassword)
		default:
			if next.Key, err = newBackupKey(in.Encryption.Password); err != nil {
				return old, err
			}
		}
	}
	if next.S3, err = mergeBackupS3(old.S3, in.S3); err != nil {
		return old, err
	}
	if next.WebDAV, err = mergeBackupWebDAV(old.WebDAV, in.WebDAV); err != nil {
		return old, err
	}
	if (next.S3.Enabled || next.WebDAV.Enabled) && next.Key == nil {
		return old, errors.New("备份包含上游账号和密码，上传到远程存储前必须设置备份密码")
	}
	if next.Schedule.Enabled && !next.Local.Enabled && !next.S3.Enabled && !next.WebDAV.Enabled {
		return old, errors.New("定时备份至少需要启用一个保存位置")
	}
	return next, nil
}

func mergeBackupS3(old, in backupS3Settings) (backupS3Settings, error) {
	for _, field := range []*string{&in.Endpoint, &in.Region, &in.Bucket, &in.Prefix, &in.AccessKeyID, &in.SecretAccessKey} {
		*field = strings.TrimSpace(*field)
	}
	in.Endpoint = strings.TrimRight(in.Endpoint, "/")
	if in.SecretAccessKey == "" {
		in.SecretAccessKey = old.SecretAccessKey
	}
	if !in.Enabled {
		return in, checkUnusedBackupURL("S3", in.Endpoint)
	}
	return in, validateBackupS3(in)
}

// checkUnusedBackupURL checks the address of a switched-off location too: it is
// stored and shown again, so it must not carry credentials.
func checkUnusedBackupURL(label, raw string) error {
	if raw == "" {
		return nil
	}
	if _, err := parseBackupURL(raw); err != nil {
		return fmt.Errorf("%s：%w", label, err)
	}
	return nil
}

// shownBackupURL hides an address stored before it was checked.
func shownBackupURL(raw string) string {
	if checkUnusedBackupURL("", raw) != nil {
		return ""
	}
	return raw
}

func validateBackupS3(cfg backupS3Settings) error {
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return errors.New("S3：请填写地址、存储桶、Access Key 和 Secret Key")
	}
	if strings.ContainsAny(cfg.Bucket, "/?#@: ") {
		return errors.New("S3：存储桶名称无效")
	}
	if _, err := newS3BackupTarget(cfg, nil); err != nil {
		return fmt.Errorf("S3：%w", err)
	}
	return nil
}

func mergeBackupWebDAV(old, in backupWebDAVSettings) (backupWebDAVSettings, error) {
	in.URL = strings.TrimSpace(in.URL)
	in.Username = strings.TrimSpace(in.Username)
	if in.Password == "" && old.Password != "" {
		// Basic authentication sends the password itself, so it must not follow
		// the address to another server without being entered again.
		if in.Enabled && !sameBackupHost(old.URL, in.URL) {
			return in, errors.New("WebDAV：更换服务器地址后，请重新输入密码")
		}
		if sameBackupHost(old.URL, in.URL) {
			in.Password = old.Password
		}
	}
	if !in.Enabled {
		return in, checkUnusedBackupURL("WebDAV", in.URL)
	}
	return in, validateBackupWebDAV(in)
}

func validateBackupWebDAV(cfg backupWebDAVSettings) error {
	if _, err := newWebDAVBackupTarget(cfg, nil); err != nil {
		return fmt.Errorf("WebDAV：%w", err)
	}
	return nil
}

func sameBackupHost(a, b string) bool {
	left, errA := parseBackupURL(a)
	right, errB := parseBackupURL(b)
	return errA == nil && errB == nil && left.Scheme == right.Scheme && strings.EqualFold(left.Host, right.Host)
}

// --- schedule ----------------------------------------------------------------

// nextBackupRun returns when the next scheduled backup is due, or zero. A
// result in the past means a run was missed while the service was down.
func nextBackupRun(schedule backupSchedule, lastAuto time.Time, loc *time.Location) time.Time {
	at, err := time.Parse("15:04", schedule.Time)
	if !schedule.Enabled || err != nil {
		return time.Time{}
	}
	slot := func(day time.Time, plus int) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day()+plus, at.Hour(), at.Minute(), 0, 0, loc)
	}
	// Runs from before the schedule was switched on do not count: turning it on
	// again must not start a backup at once.
	if lastAuto.Before(schedule.Since) {
		since := schedule.Since.In(loc)
		if first := slot(since, 0); first.After(since) {
			return first
		}
		return slot(since, 1)
	}
	return slot(lastAuto.In(loc), schedule.EveryDays)
}
