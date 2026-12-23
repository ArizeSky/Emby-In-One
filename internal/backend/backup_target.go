package backend

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// backupTarget is one place archives are kept.
type backupTarget interface {
	// Put stores size bytes of file; sum is their hex SHA-256.
	Put(ctx context.Context, name string, file *os.File, size int64, sum string) error
	// List returns name and size of every backup, in no particular order.
	List(ctx context.Context) ([]backupEntry, error)
	Open(ctx context.Context, name string) (io.ReadCloser, int64, error)
	Delete(ctx context.Context, name string) error
}

type backupEntry struct {
	Name string
	Size int64
}

const (
	backupTargetLocal  = "local"
	backupTargetS3     = "s3"
	backupTargetWebDAV = "webdav"
)

// --- local directory -----------------------------------------------------------

type localBackupTarget struct{ dir string }

func (t localBackupTarget) Put(ctx context.Context, name string, file *os.File, _ int64, _ string) (retErr error) {
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(t.dir, ".partial-*")
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(tmp, contextReader{ctx, file}); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(t.dir, name)); err != nil {
		return err
	}
	syncParentDir(t.dir)
	return nil
}

func (t localBackupTarget) List(context.Context) ([]backupEntry, error) {
	files, err := os.ReadDir(t.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []backupEntry
	for _, file := range files {
		if _, ok := parseBackupName(file.Name()); !ok || !file.Type().IsRegular() {
			continue
		}
		info, err := file.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, backupEntry{Name: file.Name(), Size: info.Size()})
	}
	return entries, nil
}

func (t localBackupTarget) Open(_ context.Context, name string) (io.ReadCloser, int64, error) {
	file, err := os.Open(filepath.Join(t.dir, name))
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

func (t localBackupTarget) Delete(_ context.Context, name string) error {
	return os.Remove(filepath.Join(t.dir, name))
}

// --- HTTP shared by S3 and WebDAV --------------------------------------------

// backupStallTimeout ends a transfer that makes no progress. There is no total
// limit: a large archive on a slow uplink may legitimately take hours.
const backupStallTimeout = 2 * time.Minute

type backupHTTP struct {
	client *http.Client
	stall  time.Duration
}

// newBackupHTTP connects directly or through the given proxy. It never falls
// back to a direct connection when the proxy is unusable.
func newBackupHTTP(proxy *ProxyConfig) (*backupHTTP, error) {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		IdleConnTimeout:     30 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
	}
	if proxy != nil {
		parsed, err := url.Parse(proxy.URL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, errors.New("所选网络代理的地址无效")
		}
		transport.Proxy = http.ProxyURL(parsed)
	}
	return &backupHTTP{stall: backupStallTimeout, client: &http.Client{
		Transport: transport,
		// Following a redirect would hand the credentials to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

var errBackupStalled = errors.New("传输超时：长时间没有进展")

type progressReader struct {
	io.Reader
	progress func()
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if n > 0 {
		p.progress()
	}
	return n, err
}

type progressBody struct {
	progressReader
	close func() error
}

func (p progressBody) Close() error { return p.close() }

// do sends req and cancels it when neither side moves for the stall timeout.
// The response body must be closed.
func (h *backupHTTP) do(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(h.stall, func() { cancel(errBackupStalled) })
	progress := func() { timer.Reset(h.stall) }
	stop := func() { timer.Stop(); cancel(nil) }
	req = req.WithContext(ctx)
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = progressBody{progressReader{req.Body, progress}, req.Body.Close}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		cause := context.Cause(ctx)
		stop()
		if errors.Is(cause, errBackupStalled) {
			return nil, errBackupStalled
		}
		// The URL in *url.Error is dropped: it adds nothing and is user input.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("连接失败：%w", err)
	}
	body := resp.Body
	resp.Body = progressBody{progressReader{body, progress}, func() error { stop(); return body.Close() }}
	return resp, nil
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

// parseBackupURL accepts an http(s) address without credentials or query.
func parseBackupURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, errors.New("地址必须以 https:// 或 http:// 开头")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("地址中不能包含账号、密码或查询参数")
	}
	return parsed, nil
}
