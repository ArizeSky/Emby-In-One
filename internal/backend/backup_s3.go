package backend

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// s3BackupTarget talks to any S3-compatible service with Signature Version 4.
type s3BackupTarget struct {
	http      *backupHTTP
	base      *url.URL // scheme and host requests go to
	root      string   // "/bucket" with path-style addressing, otherwise ""
	prefix    string   // "" or "dir/"
	region    string
	accessKey string
	secretKey string
	now       func() time.Time
}

// s3MaxObject is the largest object a single PUT may create.
const s3MaxObject = 5 << 30

var emptySHA256 = hex.EncodeToString(sha256.New().Sum(nil))

func newS3BackupTarget(cfg backupS3Settings, client *backupHTTP) (*s3BackupTarget, error) {
	endpoint, err := parseBackupURL(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if endpoint.Path != "" && endpoint.Path != "/" {
		return nil, errors.New("S3 地址不能包含路径，存储桶和目录请填在各自的输入框")
	}
	t := &s3BackupTarget{
		http: client, region: cfg.Region, accessKey: cfg.AccessKeyID, secretKey: cfg.SecretAccessKey, now: time.Now,
		base: &url.URL{Scheme: endpoint.Scheme, Host: s3Host(endpoint)},
	}
	if t.region == "" {
		t.region = "us-east-1"
	}
	if prefix := strings.Trim(cfg.Prefix, "/"); prefix != "" {
		t.prefix = prefix + "/"
	}
	host := endpoint.Hostname()
	if cfg.PathStyle || net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		t.root = "/" + cfg.Bucket
	} else {
		t.base.Host = cfg.Bucket + "." + t.base.Host
	}
	return t, nil
}

// s3Host is the form services sign: lower case, without the default port.
func s3Host(endpoint *url.URL) string {
	host := strings.ToLower(endpoint.Host)
	if endpoint.Scheme == "https" {
		return strings.TrimSuffix(host, ":443")
	}
	return strings.TrimSuffix(host, ":80")
}

// s3Encode escapes everything except RFC 3986 unreserved characters, as the
// signature requires; url.QueryEscape differs for a few of them.
func s3Encode(value string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' || keepSlash && c == '/' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func s3Query(query map[string]string) string {
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, key := range keys {
		parts[i] = s3Encode(key, false) + "=" + s3Encode(query[key], false)
	}
	return strings.Join(parts, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// sign adds the Signature Version 4 headers for the host, date and body hash.
func (t *s3BackupTarget) sign(req *http.Request, payloadHash string) {
	at := t.now().UTC()
	stamp, day := at.Format("20060102T150405Z"), at.Format("20060102")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	const signed = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		req.Method, req.URL.EscapedPath(), req.URL.RawQuery,
		"host:" + req.URL.Host + "\nx-amz-content-sha256:" + payloadHash + "\nx-amz-date:" + stamp + "\n",
		signed, payloadHash,
	}, "\n")
	digest := sha256.Sum256([]byte(canonical))
	scope := day + "/" + t.region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(digest[:])
	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+t.secretKey), day), t.region), "s3"), "aws4_request")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+t.accessKey+"/"+scope+
		",SignedHeaders="+signed+",Signature="+hex.EncodeToString(hmacSHA256(key, toSign)))
}

// send issues one signed request. key "" addresses the bucket itself.
func (t *s3BackupTarget) send(ctx context.Context, method, key string, query map[string]string, body io.Reader, size int64, sum string) (*http.Response, error) {
	target := *t.base
	target.Path = t.root + "/" + key
	target.RawPath = s3Encode(target.Path, true)
	target.RawQuery = s3Query(query)
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, errors.New("S3 地址、存储桶或目录无效")
	}
	// String and re-parsing keep the escaped form only when it is not the
	// default one; the signature needs exactly this form.
	req.URL = &target
	req.ContentLength = size
	t.sign(req, sum)
	resp, err := t.http.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer drainAndClose(resp.Body)
	return nil, s3Error(resp)
}

var s3ErrorHints = map[string]string{
	"NoSuchBucket":          "存储桶不存在",
	"NoSuchKey":             "备份文件不存在",
	"InvalidAccessKeyId":    "Access Key 不正确",
	"SignatureDoesNotMatch": "Secret Key 或区域不正确",
	"AccessDenied":          "没有访问权限，请检查密钥权限",
	"RequestTimeTooSkewed":  "本机时间不准确，请校准系统时间",
	"PermanentRedirect":     "区域或地址不正确",
}

func s3Error(resp *http.Response) error {
	var parsed struct{ Code string }
	_ = xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&parsed)
	if hint := s3ErrorHints[parsed.Code]; hint != "" {
		return fmt.Errorf("%s（%s）", hint, parsed.Code)
	}
	if len(parsed.Code) > 60 {
		parsed.Code = parsed.Code[:60]
	}
	return backupStatusError(resp.StatusCode, parsed.Code)
}

func backupStatusError(status int, detail string) error {
	suffix := fmt.Sprintf("（HTTP %d", status)
	if detail != "" {
		suffix += "，" + detail
	}
	suffix += "）"
	switch {
	case status == http.StatusUnauthorized:
		return errors.New("账号或密码不正确" + suffix)
	case status == http.StatusForbidden:
		return errors.New("没有访问权限" + suffix)
	case status == http.StatusNotFound:
		return errors.New("地址或文件不存在" + suffix)
	case status == http.StatusInsufficientStorage:
		return errors.New("存储空间不足" + suffix)
	case status == http.StatusRequestEntityTooLarge:
		return errors.New("文件超过对方允许的大小" + suffix)
	case status/100 == 3:
		return errors.New("服务器要求跳转，请填写最终地址" + suffix)
	}
	return errors.New("服务器返回错误" + suffix)
}

func (t *s3BackupTarget) Put(ctx context.Context, name string, file *os.File, size int64, sum string) error {
	if size > s3MaxObject {
		return errors.New("备份超过 5 GB，无法上传到 S3")
	}
	resp, err := t.send(ctx, http.MethodPut, t.prefix+name, nil, io.NewSectionReader(file, 0, size), size, sum)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

func (t *s3BackupTarget) List(ctx context.Context) ([]backupEntry, error) {
	var entries []backupEntry
	token := ""
	for page := 0; page < 100; page++ {
		query := map[string]string{"list-type": "2", "prefix": t.prefix + "eio-backup-", "max-keys": "1000"}
		if token != "" {
			query["continuation-token"] = token
		}
		resp, err := t.send(ctx, http.MethodGet, "", query, nil, 0, emptySHA256)
		if err != nil {
			return nil, err
		}
		var result struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []struct {
				Key  string
				Size int64
			}
			IsTruncated           bool
			NextContinuationToken string
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result)
		drainAndClose(resp.Body)
		if err != nil {
			return nil, errors.New("对方没有返回有效的 S3 列表，请检查地址")
		}
		for _, object := range result.Contents {
			name := strings.TrimPrefix(object.Key, t.prefix)
			if _, ok := parseBackupName(name); ok {
				entries = append(entries, backupEntry{Name: name, Size: object.Size})
			}
		}
		if token = result.NextContinuationToken; !result.IsTruncated || token == "" {
			break
		}
	}
	return entries, nil
}

func (t *s3BackupTarget) Open(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	resp, err := t.send(ctx, http.MethodGet, t.prefix+name, nil, nil, 0, emptySHA256)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

func (t *s3BackupTarget) Delete(ctx context.Context, name string) error {
	resp, err := t.send(ctx, http.MethodDelete, t.prefix+name, nil, nil, 0, emptySHA256)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}
