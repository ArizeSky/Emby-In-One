package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	adminBackupPath = "/admin/api/backup"
	// Uploads arrive in pieces that pass the body limit here and the 1 MB
	// default of nginx, each within the server's read timeout.
	backupUploadChunk = 1_000_000
	backupTicketTTL   = time.Minute
	backupListTimeout = 45 * time.Second
	backupTestTimeout = 90 * time.Second
)

type backupTicket struct {
	target, name string
	expires      time.Time
}

type backupUpload struct {
	id   string
	path string
	size int64
	busy bool
}

// stagedBackup is an unpacked, checked backup waiting for confirmation.
type stagedBackup struct {
	id        string
	dir       string
	name      string
	encrypted bool
	manifest  *backupManifest
}

func (a *App) registerBackupRoutes(mux *http.ServeMux) {
	admin := func(pattern string, handler func(*backupService, http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, a.withContext(a.requireAdmin(a.withBackup(handler))))
	}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		admin(method+" /admin/api/id-reset", (*backupService).handleIDReset)
	}
	admin("GET "+adminBackupPath, (*backupService).handleOverview)
	admin("PUT "+adminBackupPath+"/settings", (*backupService).handleSettings)
	admin("POST "+adminBackupPath+"/test", (*backupService).handleTest)
	admin("POST "+adminBackupPath+"/run", (*backupService).handleRun)
	admin("GET "+adminBackupPath+"/archives/{target}", (*backupService).handleList)
	admin("DELETE "+adminBackupPath+"/archives/{target}/{name}", (*backupService).handleDelete)
	admin("POST "+adminBackupPath+"/download", (*backupService).handleDownloadTicket)
	admin("POST "+adminBackupPath+"/upload", (*backupService).handleUploadStart)
	admin("PUT "+adminBackupPath+"/upload/{id}", (*backupService).handleUploadChunk)
	admin("POST "+adminBackupPath+"/restore/prepare", (*backupService).handlePrepare)
	admin("POST "+adminBackupPath+"/restore/apply", (*backupService).handleApply)
	admin("DELETE "+adminBackupPath+"/restore", (*backupService).handleCancel)
	// The browser downloads this address itself and cannot send a header. The
	// random single-use ticket stands in for the login.
	mux.HandleFunc("GET "+adminBackupPath+"/download/{ticket}", a.withBackup((*backupService).handleDownload))
}

func (a *App) withBackup(handler func(*backupService, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.Backup == nil {
			backupError(w, http.StatusServiceUnavailable, errors.New("备份功能不可用，请查看日志"))
			return
		}
		handler(a.Backup, w, r)
	}
}

func backupError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error()})
}

func backupStarted(w http.ResponseWriter, job string, err error) {
	switch {
	case errors.Is(err, errBackupBusy), errors.Is(err, errRestartPending):
		backupError(w, http.StatusConflict, err)
	case err != nil:
		backupError(w, http.StatusServiceUnavailable, err)
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"success": true, "job": job})
	}
}

// decode reads the body and answers 400 itself when it is not valid.
func (s *backupService) decode(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := decodeStrictAdminJSON(r, out); err != nil {
		backupError(w, http.StatusBadRequest, errors.New("请求格式无效"))
		return false
	}
	return true
}

// confirmed checks the administrator's password. A backup holds every upstream
// credential, so a stolen panel session alone must not be able to read one,
// send one elsewhere or replace the installation.
func (s *backupService) confirmed(w http.ResponseWriter, password string) bool {
	if !VerifyPassword(password, s.app.ConfigStore.Snapshot().Admin.Password) {
		backupError(w, http.StatusForbidden, errors.New("当前管理员密码不正确"))
		return false
	}
	return true
}

func (s *backupService) area() restoreArea {
	return restoreArea{dataDir: s.dataDir, configPath: s.app.ConfigStore.Snapshot().Path}
}

func (s *backupService) handleOverview(w http.ResponseWriter, _ *http.Request) {
	settings, state := s.store.settings(), s.store.state()
	next := nextBackupRun(settings.Schedule, state.LastAuto, time.Local)
	encrypted := settings.Key != nil
	s3, webdav := settings.S3, settings.WebDAV
	view := map[string]any{
		"version":    settings.Version,
		"schedule":   map[string]any{"enabled": settings.Schedule.Enabled, "everyDays": settings.Schedule.EveryDays, "time": settings.Schedule.Time},
		"keep":       settings.Keep,
		"encryption": map[string]any{"enabled": encrypted},
		"local":      settings.Local,
		"s3": map[string]any{"enabled": s3.Enabled, "endpoint": shownBackupURL(s3.Endpoint), "region": s3.Region, "bucket": s3.Bucket, "prefix": s3.Prefix,
			"accessKeyId": s3.AccessKeyID, "secretSet": s3.SecretAccessKey != "", "pathStyle": s3.PathStyle, "proxyId": s3.ProxyID},
		"webdav": map[string]any{"enabled": webdav.Enabled, "url": shownBackupURL(webdav.URL), "username": webdav.Username,
			"passwordSet": webdav.Password != "", "proxyId": webdav.ProxyID},
	}
	proxies := []map[string]any{}
	for _, proxy := range s.app.ConfigStore.Snapshot().Proxies {
		proxies = append(proxies, map[string]any{"id": proxy.ID, "name": proxy.Name})
	}
	zone, offset := time.Now().Zone()
	payload := map[string]any{
		"settings": view, "results": state.Results, "proxies": proxies,
		"defaultDir": filepath.Join(s.dataDir, "backups"), "databaseBytes": databaseBytes(s.dataDir),
		"timezone":   fmt.Sprintf("%s, UTC%+03d:%02d", zone, offset/3600, max(offset, -offset)%3600/60),
		"canRestart": s.app.canRestart(), "chunkBytes": backupUploadChunk,
		"startedAt": s.app.metrics.startedAt.UTC().Format(time.RFC3339Nano),
	}
	if !next.IsZero() {
		payload["next"] = next
	}
	if !state.RetryAt.IsZero() {
		payload["retryAt"] = state.RetryAt
	}
	if restore, err := s.area().load(); err == nil && restore != nil {
		payload["restore"] = map[string]any{"phase": restore.Phase, "at": restore.At, "backupAt": restore.BackupAt, "message": restore.Message}
	}
	s.mu.Lock()
	if s.job != nil {
		payload["job"] = *s.job
	}
	if s.staged != nil {
		payload["staged"] = map[string]any{
			"id": s.staged.id, "name": s.staged.name, "encrypted": s.staged.encrypted,
			"createdAt": s.staged.manifest.CreatedAt, "appVersion": s.staged.manifest.AppVersion,
			"serverName": s.staged.manifest.ServerName, "upstreams": s.staged.manifest.Upstreams, "users": s.staged.manifest.Users,
			"sameServer": s.staged.manifest.ServerID == s.app.ConfigStore.Snapshot().Server.ID,
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, payload)
}

func (s *backupService) handleSettings(w http.ResponseWriter, r *http.Request) {
	var input backupSettingsInput
	if !s.decode(w, r, &input) || !s.confirmed(w, input.CurrentPassword) {
		return
	}
	// Serialised with deleting a proxy.
	s.app.adminMutationMu.Lock()
	defer s.app.adminMutationMu.Unlock()
	current := s.store.settings()
	if input.Version == "" || input.Version != current.Version {
		backupError(w, http.StatusConflict, errors.New("备份设置已变化，输入已保留，请重新打开设置后核对并保存"))
		return
	}
	next, err := mergeBackupSettings(current, input, time.Now())
	if err == nil {
		for _, name := range enabledBackupTargets(next) {
			target, targetErr := s.target(next, name)
			if local, ok := target.(localBackupTarget); ok && targetErr == nil {
				targetErr = local.checkWritable()
			}
			if targetErr != nil {
				err = fmt.Errorf("%s：%w", strings.TrimSpace(backupTargetLabel(name)), targetErr)
				break
			}
		}
	}
	if err != nil {
		backupError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.setSettings(next); err != nil {
		backupError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleTest writes, lists, reads back and removes a small file with the unsaved settings.
func (s *backupService) handleTest(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Target string               `json:"target"`
		Local  backupLocalSettings  `json:"local"`
		S3     backupS3Settings     `json:"s3"`
		WebDAV backupWebDAVSettings `json:"webdav"`
	}
	if !s.decode(w, r, &input) {
		return
	}
	settings := s.store.settings()
	var err error
	input.S3.Enabled, input.WebDAV.Enabled = true, true
	switch input.Target {
	case backupTargetLocal:
		if settings.Local = input.Local; input.Local.Dir != "" && !filepath.IsAbs(input.Local.Dir) {
			err = errors.New("本机备份目录必须是绝对路径")
		}
	case backupTargetS3:
		settings.S3, err = mergeBackupS3(settings.S3, input.S3)
	case backupTargetWebDAV:
		settings.WebDAV, err = mergeBackupWebDAV(settings.WebDAV, input.WebDAV)
	}
	var target backupTarget
	if err == nil {
		target, err = s.target(settings, input.Target)
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), backupTestTimeout)
		defer cancel()
		err = s.tryTarget(ctx, target)
	}
	if err != nil {
		backupError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *backupService) tryTarget(ctx context.Context, target backupTarget) error {
	dir, err := s.tempDir("test-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.WriteString("Emby-In-One connection test\n"); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	size, sum, err := fileDigest(ctx, file)
	if err != nil {
		return err
	}
	// A random instance tag keeps the probe apart from every real backup.
	name := backupName(randomHex(8), backupKindManual, time.Now(), false)
	if err := target.Put(ctx, name, file, size, sum); err != nil {
		return fmt.Errorf("写入失败：%w", err)
	}
	entries, err := target.List(ctx)
	if err == nil {
		err = confirmStoredBackup(ctx, target, entries, name, size, sum)
	}
	if err == nil {
		err = confirmReadable(ctx, target, name, size, sum)
	}
	deleteErr := target.Delete(ctx, name)
	if err != nil {
		return fmt.Errorf("读取失败：%w", err)
	}
	if deleteErr != nil {
		return fmt.Errorf("可以写入，但无法删除旧备份：%w", deleteErr)
	}
	return nil
}

// confirmReadable finds the servers that store a backup but cannot return it.
func confirmReadable(ctx context.Context, target backupTarget, name string, size int64, sum string) error {
	body, _, err := target.Open(ctx, name)
	if err != nil {
		return err
	}
	defer body.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, io.LimitReader(contextReader{ctx, body}, size+1)); err != nil {
		return err
	}
	if hex.EncodeToString(digest.Sum(nil)) != sum {
		return errors.New("取回的内容与写入的不一致")
	}
	return nil
}

func (s *backupService) handleRun(w http.ResponseWriter, _ *http.Request) {
	settings := s.store.settings()
	targets := enabledBackupTargets(settings)
	if len(targets) == 0 {
		backupError(w, http.StatusBadRequest, errBackupNoTarget)
		return
	}
	job, err := s.start("backup", func(ctx context.Context) error {
		_, err := s.run(ctx, settings, backupKindManual, targets)
		return err
	})
	backupStarted(w, job, err)
}

// --- stored archives ---------------------------------------------------------

func (s *backupService) handleList(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), backupListTimeout)
	defer cancel()
	target, err := s.target(s.store.settings(), r.PathValue("target"))
	var entries []backupEntry
	if err == nil {
		entries, err = target.List(ctx)
	}
	if err != nil {
		backupError(w, http.StatusBadGateway, err)
		return
	}
	own := backupInstanceTag(s.app.ConfigStore.Snapshot().Server.ID)
	sort.Slice(entries, func(i, j int) bool {
		a, _ := parseBackupName(entries[i].Name)
		b, _ := parseBackupName(entries[j].Name)
		return a.CreatedAt.After(b.CreatedAt)
	})
	list := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		info, _ := parseBackupName(entry.Name)
		list = append(list, map[string]any{"name": entry.Name, "size": entry.Size, "createdAt": info.CreatedAt,
			"kind": info.Kind, "encrypted": info.Encrypted, "own": info.Instance == own})
	}
	writeJSON(w, http.StatusOK, map[string]any{"archives": list})
}

// archive resolves a stored backup. The strict name pattern is also what keeps
// the name from leaving the target's directory.
func (s *backupService) archive(w http.ResponseWriter, targetName, name string) (backupTarget, bool) {
	if _, ok := parseBackupName(name); !ok {
		backupError(w, http.StatusBadRequest, errors.New("备份文件名无效"))
		return nil, false
	}
	target, err := s.target(s.store.settings(), targetName)
	if err != nil {
		backupError(w, http.StatusBadRequest, err)
		return nil, false
	}
	return target, true
}

func (s *backupService) handleDelete(w http.ResponseWriter, r *http.Request) {
	target, ok := s.archive(w, r.PathValue("target"), r.PathValue("name"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), backupListTimeout)
	defer cancel()
	if err := target.Delete(ctx, r.PathValue("name")); err != nil {
		backupError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *backupService) handleDownloadTicket(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Target          string `json:"target"`
		Name            string `json:"name"`
		CurrentPassword string `json:"currentPassword"`
	}
	if !s.decode(w, r, &input) || !s.confirmed(w, input.CurrentPassword) {
		return
	}
	if _, ok := s.archive(w, input.Target, input.Name); !ok {
		return
	}
	id, now := randomHex(32), time.Now()
	s.mu.Lock()
	for key, ticket := range s.tickets {
		if now.After(ticket.expires) {
			delete(s.tickets, key)
		}
	}
	s.tickets[id] = backupTicket{target: input.Target, name: input.Name, expires: now.Add(backupTicketTTL)}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"url": adminBackupPath + "/download/" + id})
}

func (s *backupService) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { // a GET pattern also matches HEAD, which must not use up the ticket
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	ticket, ok := s.tickets[r.PathValue("ticket")]
	delete(s.tickets, r.PathValue("ticket"))
	s.mu.Unlock()
	if !ok || time.Now().After(ticket.expires) {
		backupError(w, http.StatusNotFound, errors.New("下载链接已失效，请重新点击下载"))
		return
	}
	target, ok := s.archive(w, ticket.target, ticket.name)
	if !ok {
		return
	}
	body, size, err := target.Open(r.Context(), ticket.name)
	if err != nil {
		backupError(w, http.StatusBadGateway, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": ticket.name}))
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if _, err := io.Copy(w, body); err != nil && r.Context().Err() == nil {
		s.app.Logger.Warnf("Backup download of %s ended early: %v", ticket.name, err)
	}
}

// --- restoring ---------------------------------------------------------------

func (s *backupService) handleUploadStart(w http.ResponseWriter, _ *http.Request) {
	dir, err := s.tempDir("upload-")
	if err != nil {
		backupError(w, http.StatusInternalServerError, err)
		return
	}
	upload := &backupUpload{id: randomHex(16), path: filepath.Join(dir, "archive")}
	s.mu.Lock()
	previous := s.upload
	if s.job != nil && s.job.Running || previous != nil && previous.busy {
		s.mu.Unlock()
		_ = os.RemoveAll(dir)
		backupError(w, http.StatusConflict, errBackupBusy)
		return
	}
	s.upload = upload
	s.mu.Unlock()
	if previous != nil {
		_ = os.RemoveAll(filepath.Dir(previous.path))
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": upload.id})
}

func (s *backupService) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	s.mu.Lock()
	upload := s.upload
	switch {
	case err != nil || upload == nil || upload.id != r.PathValue("id"):
		s.mu.Unlock()
		backupError(w, http.StatusNotFound, errors.New("上传已失效，请重新选择文件"))
		return
	case upload.busy || s.job != nil && s.job.Running && s.job.Kind == "prepare" || offset > upload.size || offset < 0:
		s.mu.Unlock()
		backupError(w, http.StatusConflict, errors.New("上传顺序错误，请重新选择文件"))
		return
	}
	upload.busy = true
	s.mu.Unlock()
	written, err := writeUploadChunk(upload.path, offset, io.LimitReader(r.Body, backupUploadChunk+1))
	s.mu.Lock()
	upload.busy = false
	if err == nil {
		// A repeated piece after a lost answer lands on the same bytes.
		upload.size = offset + written
	}
	size := upload.size
	s.mu.Unlock()
	if err != nil {
		backupError(w, http.StatusInternalServerError, fmt.Errorf("保存上传内容失败：%w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"size": size})
}

func writeUploadChunk(path string, offset int64, body io.Reader) (int64, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return 0, err
	}
	if len(data) > backupUploadChunk {
		return 0, errors.New("分片过大")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, PrivateFileMode())
	if err != nil {
		return 0, err
	}
	_, err = file.WriteAt(data, offset)
	if err == nil {
		err = file.Truncate(offset + int64(len(data)))
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return int64(len(data)), err
}

// unpackBackupFile extracts and checks an archive file.
func unpackBackupFile(source, dir, password string, stored *backupKey) (*backupManifest, bool, error) {
	file, err := os.Open(source)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	return unpackBackup(context.Background(), file, dir, password, stored)
}

func unpackBackup(ctx context.Context, r io.Reader, dir, password string, stored *backupKey) (*backupManifest, bool, error) {
	plain, encrypted, err := openBackupStream(r, password, stored)
	if err != nil {
		return nil, encrypted, err
	}
	manifest, err := extractBackup(ctx, plain, dir)
	if err != nil {
		return nil, encrypted, err
	}
	return manifest, encrypted, checkExtractedBackup(dir)
}

func (s *backupService) handlePrepare(w http.ResponseWriter, r *http.Request) {
	var input struct {
		UploadID string `json:"uploadId"`
		FileName string `json:"fileName"`
		Target   string `json:"target"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !s.decode(w, r, &input) {
		return
	}
	var open func(ctx context.Context) (io.ReadCloser, error)
	label := input.Name
	if input.UploadID != "" {
		label = input.FileName
		s.mu.Lock()
		upload := s.upload
		busy := upload != nil && upload.busy
		s.mu.Unlock()
		if busy {
			backupError(w, http.StatusConflict, errBackupBusy)
			return
		}
		if upload == nil || upload.id != input.UploadID {
			backupError(w, http.StatusNotFound, errors.New("上传已失效，请重新选择文件"))
			return
		}
		open = func(context.Context) (io.ReadCloser, error) { return os.Open(upload.path) }
	} else {
		target, ok := s.archive(w, input.Target, input.Name)
		if !ok {
			return
		}
		open = func(ctx context.Context) (io.ReadCloser, error) {
			body, _, err := target.Open(ctx, input.Name)
			return body, err
		}
	}
	job, err := s.start("prepare", func(ctx context.Context) (retErr error) {
		s.dropStaged()
		s.phase("正在读取并检查备份")
		body, err := open(ctx)
		if err != nil {
			return err
		}
		defer body.Close()
		dir, err := s.tempDir("stage-")
		if err != nil {
			return err
		}
		defer func() {
			if retErr != nil {
				_ = os.RemoveAll(dir)
			}
		}()
		manifest, encrypted, err := unpackBackup(ctx, body, dir, input.Password, s.store.settings().Key)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.staged = &stagedBackup{id: randomHex(16), dir: dir, name: label, encrypted: encrypted, manifest: manifest}
		var used *backupUpload
		if input.UploadID != "" {
			used, s.upload = s.upload, nil
		}
		s.mu.Unlock()
		if used != nil {
			_ = body.Close()
			_ = os.RemoveAll(filepath.Dir(used.path))
		}
		return nil
	})
	backupStarted(w, job, err)
}

func (s *backupService) dropStaged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropStagedLocked()
}

func (s *backupService) dropStagedLocked() {
	staged := s.staged
	s.staged = nil
	if staged != nil {
		_ = os.RemoveAll(staged.dir)
	}
}

// handleApply backs up the present state, schedules the staged backup and
// restarts. Where the program cannot restart itself the restore stays pending.
func (s *backupService) handleApply(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID              string `json:"id"`
		CurrentPassword string `json:"currentPassword"`
	}
	if !s.decode(w, r, &input) || !s.confirmed(w, input.CurrentPassword) {
		return
	}
	s.mu.Lock()
	staged := s.staged
	s.mu.Unlock()
	if staged == nil || staged.id != input.ID {
		backupError(w, http.StatusNotFound, errors.New("待恢复的备份已失效，请重新选择"))
		return
	}
	job, err := s.start("apply", func(ctx context.Context) error {
		// It may have been cancelled before this job held the slot. From here on
		// cancelling is refused.
		s.mu.Lock()
		valid := s.staged == staged
		s.mu.Unlock()
		if !valid {
			return errors.New("待恢复的备份已失效，请重新选择")
		}
		if _, err := s.run(ctx, s.store.settings(), backupKindPreRestore, []string{backupTargetLocal}); err != nil {
			return fmt.Errorf("恢复前备份当前数据失败，未做任何改动：%w", err)
		}
		s.phase("正在准备重启")
		// No settings change may land between reading the config and the restart
		// request, or it would silently be lost.
		s.app.adminMutationMu.Lock()
		defer s.app.adminMutationMu.Unlock()
		if err := s.area().schedule(staged.dir, staged.manifest, s.app.ConfigStore.Snapshot(), false); err != nil {
			s.dropStaged() // it may be half moved
			return err
		}
		s.mu.Lock()
		s.staged = nil
		s.mu.Unlock()
		if s.app.canRestart() {
			s.app.requestRestart("to restore a backup")
		}
		return nil
	})
	backupStarted(w, job, err)
}

// handleCancel drops the checked backup with the given id. Without one it cancels
// the restore waiting for the next start, or clears the last result.
func (s *backupService) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	s.mu.Lock()
	running := s.job != nil && s.job.Running
	if !running && s.staged != nil && s.staged.id == id {
		s.dropStagedLocked()
	}
	s.mu.Unlock()
	if running {
		backupError(w, http.StatusConflict, errBackupBusy)
		return
	}
	if id == "" {
		if err := s.area().cancel(); err != nil {
			backupError(w, http.StatusConflict, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}
