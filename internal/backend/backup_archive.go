package backend

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	backupFormat       = 1
	backupManifestName = "manifest.json"
	backupConfigName   = "config.yaml"
	backupDatabaseName = "mappings.db"
	// Everything except the database is small; the bound only stops a crafted
	// archive from filling the disk through them.
	backupSmallFileLimit = 64 << 20
	backupMaxFiles       = 20000
	// A compacted database never shrinks anywhere near this much; only an archive
	// made to fill the disk does.
	backupInflateRatio = 200
)

// backupDataFiles are the files besides config and database that hold state.
// Logs are left out, and so is backup.json: a restored machine keeps its own
// destinations, and an archive never carries the keys to where it is stored.
var backupDataFiles = []string{"tokens.json", "captured-headers.json", "ua-library.json"}

type backupFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type backupManifest struct {
	Format     int          `json:"format"`
	CreatedAt  time.Time    `json:"createdAt"`
	AppVersion string       `json:"appVersion"`
	ServerID   string       `json:"serverId"`
	ServerName string       `json:"serverName"`
	Upstreams  int          `json:"upstreams"`
	Users      int          `json:"users"`
	Files      []backupFile `json:"files"`
}

// --- names -------------------------------------------------------------------

const (
	backupKindAuto       = "auto"
	backupKindManual     = "manual"
	backupKindPreRestore = "prerestore"
	backupKindPreReset   = "prereset"
	backupTimeLayout     = "20060102T150405Z"
)

var backupNamePattern = regexp.MustCompile(`^eio-backup-([0-9a-f]{8})-(\d{8}T\d{6}Z)-(auto|manual|prerestore|prereset)\.tar\.gz(\.enc)?$`)

type backupNameInfo struct {
	Instance  string
	CreatedAt time.Time
	Kind      string
	Encrypted bool
}

// backupInstanceTag separates installations that share one destination.
func backupInstanceTag(serverID string) string {
	sum := sha256.Sum256([]byte(serverID))
	return hex.EncodeToString(sum[:4])
}

func backupName(serverID, kind string, at time.Time, encrypted bool) string {
	name := "eio-backup-" + backupInstanceTag(serverID) + "-" + at.UTC().Format(backupTimeLayout) + "-" + kind + ".tar.gz"
	if encrypted {
		name += ".enc"
	}
	return name
}

func parseBackupName(name string) (backupNameInfo, bool) {
	m := backupNamePattern.FindStringSubmatch(name)
	if m == nil {
		return backupNameInfo{}, false
	}
	at, err := time.Parse(backupTimeLayout, m[2])
	if err != nil {
		return backupNameInfo{}, false
	}
	return backupNameInfo{Instance: m[1], CreatedAt: at, Kind: m[3], Encrypted: m[4] != ""}, true
}

// --- writing -----------------------------------------------------------------

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type backupWriter struct {
	ctx   context.Context
	tar   *tar.Writer
	at    time.Time
	files []backupFile
}

// addFile writes one opened file. The size is taken from the handle, so a file
// that is atomically replaced meanwhile still goes in as one consistent version.
func (b *backupWriter) addFile(name string, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	return b.add(name, info.Size(), file)
}

func (b *backupWriter) add(name string, size int64, r io.Reader) error {
	if err := b.tar.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, ModTime: b.at, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	digest := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(b.tar, digest), contextReader{b.ctx, r}, size); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	b.files = append(b.files, backupFile{Name: name, Size: size, SHA256: hex.EncodeToString(digest.Sum(nil))})
	return nil
}

func (b *backupWriter) addPath(name, source string) error {
	file, err := os.Open(source)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // optional, or a theme removed meanwhile
	}
	if err != nil {
		return err
	}
	defer file.Close()
	return b.addFile(name, file)
}

func (b *backupWriter) addTree(prefix, root string) error {
	return filepath.WalkDir(root, func(current string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.HasPrefix(entry.Name(), ".") && entry.IsDir() {
			return filepath.SkipDir // unfinished installs and removals
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		return b.addPath(path.Join(prefix, filepath.ToSlash(rel)), current)
	})
}

// writeBackupArchive creates the archive at target. workDir receives the
// temporary database snapshot, which is as large as the compacted database.
func (a *App) writeBackupArchive(ctx context.Context, target, workDir string, at time.Time, key *backupKey) (retErr error) {
	snapshotPath := filepath.Join(workDir, "snapshot.db")
	defer os.Remove(snapshotPath)
	themesPath := filepath.Join(workDir, "themes-snapshot")
	defer os.RemoveAll(themesPath)
	cfg, small, users, err := a.snapshotForBackup(snapshotPath, themesPath)
	if err != nil {
		return err
	}

	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, PrivateFileMode())
	if err != nil {
		return err
	}
	defer func() {
		if err := out.Close(); retErr == nil {
			retErr = err
		}
		if retErr != nil {
			_ = os.Remove(target)
		}
	}()
	var sink io.Writer = out
	var encrypter *backupEncrypter
	if key != nil {
		if encrypter, err = newBackupEncrypter(out, key); err != nil {
			return err
		}
		sink = encrypter
	}
	// The low-priority goal is little CPU on a one-core machine, not the
	// smallest file.
	zipper, _ := gzip.NewWriterLevel(sink, gzip.BestSpeed)
	b := &backupWriter{ctx: ctx, tar: tar.NewWriter(zipper), at: at}

	config := renderConfigYAML(&cfg)
	if err := b.add(backupConfigName, int64(len(config)), strings.NewReader(config)); err != nil {
		return err
	}
	if err := b.addPath(backupDatabaseName, snapshotPath); err != nil {
		return err
	}
	for _, name := range backupDataFiles {
		if data, ok := small[name]; ok {
			if err := b.add(name, int64(len(data)), bytes.NewReader(data)); err != nil {
				return err
			}
		}
	}
	if err := b.addTree(ThemeStoreDirName, themesPath); err != nil {
		return err
	}
	manifest := backupManifest{
		Format: backupFormat, CreatedAt: at.UTC(), AppVersion: a.Version,
		ServerID: cfg.Server.ID, ServerName: cfg.Server.Name, Upstreams: len(cfg.Upstream), Users: users, Files: b.files,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := b.add(backupManifestName, int64(len(raw)), strings.NewReader(string(raw))); err != nil {
		return err
	}
	if err := b.tar.Close(); err != nil {
		return err
	}
	if err := zipper.Close(); err != nil {
		return err
	}
	if encrypter != nil {
		if err := encrypter.Close(); err != nil {
			return err
		}
	}
	return out.Sync()
}

// snapshotForBackup reads everything a backup holds as of one moment.
// Administrative changes touch config, database and files together, and theme
// changes touch database and directories; neither may land in between.
func (a *App) snapshotForBackup(database, themes string) (cfg Config, small map[string][]byte, users int, err error) {
	a.adminMutationMu.Lock()
	defer a.adminMutationMu.Unlock()
	if a.ThemeStore != nil {
		a.ThemeStore.mu.RLock()
		defer a.ThemeStore.mu.RUnlock()
	}
	cfg = a.ConfigStore.Snapshot()
	if err = snapshotDatabase(a.IDStore.DB(), filepath.Join(cfg.DataDir, backupDatabaseName), database); err != nil {
		return cfg, nil, 0, fmt.Errorf("导出数据库失败：%w", err)
	}
	small = map[string][]byte{}
	for _, name := range backupDataFiles {
		data, err := os.ReadFile(filepath.Join(cfg.DataDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return cfg, nil, 0, err
		}
		small[name] = data
	}
	if err = os.CopyFS(themes, os.DirFS(filepath.Join(cfg.DataDir, ThemeStoreDirName))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return cfg, nil, 0, err
	}
	if a.UserStore != nil {
		users = len(a.UserStore.List())
	}
	return cfg, small, users, nil
}

// snapshotDatabase writes a consistent, compacted copy of the live database. In
// WAL mode it reads through its own connection, so playback and browsing go on
// while a large database is copied. Other journal modes would let that reader
// block writers, so there the copy takes the shared connection's lock instead.
func snapshotDatabase(db *sqliteDB, dbPath, target string) error {
	if db == nil {
		return errors.New("数据库不可用")
	}
	mode, err := db.queryText("PRAGMA journal_mode")
	if err != nil {
		return err
	}
	if strings.EqualFold(mode, "wal") {
		reader, err := openSQLite(dbPath)
		if err != nil {
			return err
		}
		err = reader.execParams("VACUUM INTO ?", target)
		if closeErr := closeSQLite(reader); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	} else if err := db.withWriteLock(func() error { return db.execParams("VACUUM INTO ?", target) }); err != nil {
		return err
	}
	return os.Chmod(target, PrivateFileMode())
}

// --- reading -----------------------------------------------------------------

func backupEntryAllowed(name string) bool {
	switch name {
	case backupManifestName, backupConfigName, backupDatabaseName:
		return true
	}
	for _, known := range backupDataFiles {
		if name == known {
			return true
		}
	}
	return strings.HasPrefix(name, ThemeStoreDirName+"/") && path.Clean(name) == name &&
		filepath.IsLocal(filepath.FromSlash(name))
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// inflateGuard ends an archive that unpacks to far more than any real one.
type inflateGuard struct {
	r      io.Reader
	packed *countingReader
	n      int64
}

func (g *inflateGuard) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	if g.n += int64(n); g.n > backupSmallFileLimit+backupInflateRatio*g.packed.n {
		return 0, fmt.Errorf("%w（解压后的内容异常大）", errBackupCorrupt)
	}
	return n, err
}

// extractBackup unpacks a plain archive into dir, which must be empty, and
// checks every file against the manifest. Nothing outside the known names is
// ever written.
func extractBackup(ctx context.Context, r io.Reader, dir string) (*backupManifest, error) {
	broken := func(err error) error {
		if errors.Is(err, errBackupPassword) || errors.Is(err, errBackupCorrupt) || ctx.Err() != nil {
			return err
		}
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return err // a local disk problem, not a bad archive
		}
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) {
			return err
		}
		return fmt.Errorf("%w（%v）", errBackupCorrupt, err)
	}
	packed := &countingReader{r: contextReader{ctx, r}}
	zipper, err := gzip.NewReader(packed)
	if err != nil {
		if errors.Is(err, gzip.ErrHeader) || errors.Is(err, io.EOF) {
			return nil, errors.New("这不是 Emby-In-One 的备份文件")
		}
		return nil, broken(err)
	}
	plain := &inflateGuard{r: zipper, packed: packed}
	reader := tar.NewReader(plain)
	seen := map[string]backupFile{}
	var manifest *backupManifest
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, broken(err)
		}
		name := header.Name
		if header.Typeflag != tar.TypeReg || !backupEntryAllowed(name) || len(seen) >= backupMaxFiles || manifest != nil {
			return nil, fmt.Errorf("%w（意外的内容 %q）", errBackupCorrupt, name)
		}
		// A sparse file takes a few bytes here and any size on the disk. The
		// program never writes one.
		for key := range header.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return nil, fmt.Errorf("%w（意外的内容 %q）", errBackupCorrupt, name)
			}
		}
		if name != backupDatabaseName && header.Size > backupSmallFileLimit {
			return nil, fmt.Errorf("%w（%q 过大）", errBackupCorrupt, name)
		}
		if name == backupManifestName {
			manifest = &backupManifest{}
			if err := json.NewDecoder(reader).Decode(manifest); err != nil {
				return nil, broken(err)
			}
			continue
		}
		digest := sha256.New()
		if err := extractBackupFile(filepath.Join(dir, filepath.FromSlash(name)), reader, digest); err != nil {
			return nil, broken(err)
		}
		seen[name] = backupFile{Name: name, Size: header.Size, SHA256: hex.EncodeToString(digest.Sum(nil))}
	}
	// Reach the end of the stream: the gzip checksum and the final encrypted
	// chunk are only verified there.
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return nil, broken(err)
	}
	if manifest == nil {
		return nil, errBackupCorrupt
	}
	if manifest.Format != backupFormat {
		return nil, fmt.Errorf("备份格式版本 %d 不受支持，请先升级 Emby-In-One", manifest.Format)
	}
	// Every file must be listed exactly once.
	for _, file := range manifest.Files {
		if found, ok := seen[file.Name]; !ok || found != file {
			return nil, errBackupCorrupt
		}
		delete(seen, file.Name)
	}
	if len(seen) != 0 {
		return nil, errBackupCorrupt
	}
	return manifest, nil
}

func extractBackupFile(target string, r io.Reader, digest hash.Hash) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, PrivateFileMode())
	if err != nil {
		return err
	}
	if _, err = io.Copy(io.MultiWriter(out, digest), r); err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// checkExtractedBackup proves that the unpacked config and database are usable
// before anything live is touched.
func checkExtractedBackup(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, backupConfigName))
	if err != nil {
		return errors.New("备份缺少配置文件")
	}
	cfg, err := parseConfigYAML(string(raw))
	if err != nil {
		return fmt.Errorf("备份中的配置无效：%w", err)
	}
	if cfg.Admin.Username == "" || cfg.Admin.Password == "" || cfg.Server.ID == "" {
		return errors.New("备份中的配置不完整")
	}
	if err := validateTimeouts(cfg.Timeouts); err != nil {
		return fmt.Errorf("备份中的配置无效：%w", err)
	}
	dbPath := filepath.Join(dir, backupDatabaseName)
	if _, err := os.Stat(dbPath); err != nil {
		return errors.New("备份缺少数据库")
	}
	db, err := openSQLite(dbPath)
	if err != nil {
		return fmt.Errorf("备份中的数据库无法打开：%w", err)
	}
	result, err := db.queryText("PRAGMA quick_check")
	if err == nil && !strings.EqualFold(result, "ok") {
		err = errors.New(result)
	}
	if err == nil {
		_, err = db.queryText("SELECT COUNT(*) FROM id_mappings")
	}
	if closeErr := closeSQLite(db); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("备份中的数据库已损坏：%w", err)
	}
	return nil
}
