package backend

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
)

// webdavBackupTarget keeps archives in one WebDAV directory.
type webdavBackupTarget struct {
	http     *backupHTTP
	dir      *url.URL // always ends in "/"
	username string
	password string
}

func newWebDAVBackupTarget(cfg backupWebDAVSettings, client *backupHTTP) (*webdavBackupTarget, error) {
	dir, err := parseBackupURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	return &webdavBackupTarget{http: client, dir: dir.JoinPath("/"), username: cfg.Username, password: cfg.Password}, nil
}

func (t *webdavBackupTarget) send(ctx context.Context, method string, target *url.URL, header map[string]string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, errors.New("WebDAV 地址无效")
	}
	req.ContentLength = size
	for key, value := range header {
		req.Header.Set(key, value)
	}
	if t.username != "" || t.password != "" {
		req.SetBasicAuth(t.username, t.password)
	}
	return t.http.do(req)
}

// makeDir creates dir and, when the server reports a missing parent, the parents.
func (t *webdavBackupTarget) makeDir(ctx context.Context, dir *url.URL) error {
	resp, err := t.send(ctx, "MKCOL", dir, nil, nil, 0)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	switch {
	case resp.StatusCode/100 == 2, resp.StatusCode == http.StatusMethodNotAllowed: // created, or already there
		return nil
	case resp.StatusCode == http.StatusConflict && strings.Trim(dir.Path, "/") != "":
		if err := t.makeDir(ctx, dir.JoinPath("../")); err != nil {
			return err
		}
		resp, err := t.send(ctx, "MKCOL", dir, nil, nil, 0)
		if err != nil {
			return err
		}
		drainAndClose(resp.Body)
		if resp.StatusCode/100 == 2 {
			return nil
		}
		return backupStatusError(resp.StatusCode, "无法创建目录")
	}
	return backupStatusError(resp.StatusCode, "无法创建目录")
}

func (t *webdavBackupTarget) Put(ctx context.Context, name string, file *os.File, size int64, _ string) error {
	if _, exists, err := t.list(ctx); err != nil {
		return err
	} else if !exists {
		if err := t.makeDir(ctx, t.dir); err != nil {
			return err
		}
	}
	resp, err := t.send(ctx, http.MethodPut, t.dir.JoinPath(name), map[string]string{"Content-Type": "application/octet-stream"},
		io.NewSectionReader(file, 0, size), size)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	if resp.StatusCode/100 != 2 {
		return backupStatusError(resp.StatusCode, "")
	}
	return nil
}

func (t *webdavBackupTarget) List(ctx context.Context) ([]backupEntry, error) {
	entries, _, err := t.list(ctx)
	return entries, err
}

// list also reports whether the directory exists yet.
func (t *webdavBackupTarget) list(ctx context.Context) ([]backupEntry, bool, error) {
	const query = `<?xml version="1.0" encoding="utf-8"?><propfind xmlns="DAV:"><prop><getcontentlength/></prop></propfind>`
	resp, err := t.send(ctx, "PROPFIND", t.dir, map[string]string{"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
		strings.NewReader(query), int64(len(query)))
	if err != nil {
		return nil, false, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusMultiStatus {
		return nil, false, backupStatusError(resp.StatusCode, "")
	}
	var result struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Href  string `xml:"DAV: href"`
			Props []struct {
				Status string `xml:"DAV: status"`
				Size   string `xml:"DAV: prop>getcontentlength"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result); err != nil {
		return nil, false, errors.New("对方没有返回有效的 WebDAV 列表，请检查地址")
	}
	var entries []backupEntry
	for _, item := range result.Responses {
		href, err := url.PathUnescape(strings.TrimSpace(item.Href))
		if err != nil {
			continue
		}
		name := path.Base(href)
		if _, ok := parseBackupName(name); !ok {
			continue
		}
		entry := backupEntry{Name: name, Size: -1}
		// Servers may answer an unknown size with an empty element, in a
		// propstat of its own with status 404.
		for _, prop := range item.Props {
			if size, err := strconv.ParseInt(strings.TrimSpace(prop.Size), 10, 64); err == nil && !strings.Contains(prop.Status, " 404") {
				entry.Size = size
				break
			}
		}
		entries = append(entries, entry)
	}
	return entries, true, nil
}

// Open follows redirects, unlike every other request: AList and OpenList answer
// a download with the cloud drive's own address. The credentials stay behind
// when the address is on another server.
func (t *webdavBackupTarget) Open(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	resp, err := t.send(ctx, http.MethodGet, t.dir.JoinPath(name), nil, nil, 0)
	target := t.dir.JoinPath(name)
	for hop := 0; err == nil && hop < 5 && resp.StatusCode/100 == 3 && resp.Header.Get("Location") != ""; hop++ {
		next, parseErr := target.Parse(resp.Header.Get("Location"))
		if parseErr != nil || next.Scheme != "https" && next.Scheme != "http" || next.Host == "" {
			break
		}
		drainAndClose(resp.Body)
		if target = next; target.Scheme == t.dir.Scheme && strings.EqualFold(target.Host, t.dir.Host) {
			resp, err = t.send(ctx, http.MethodGet, target, nil, nil, 0)
			continue
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if reqErr != nil {
			return nil, 0, errors.New("服务器返回了无效的跳转地址")
		}
		resp, err = t.http.do(req)
	}
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		drainAndClose(resp.Body)
		return nil, 0, backupStatusError(resp.StatusCode, "")
	}
	return resp.Body, resp.ContentLength, nil
}

func (t *webdavBackupTarget) Delete(ctx context.Context, name string) error {
	resp, err := t.send(ctx, http.MethodDelete, t.dir.JoinPath(name), nil, nil, 0)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	if resp.StatusCode/100 != 2 {
		return backupStatusError(resp.StatusCode, "")
	}
	return nil
}
