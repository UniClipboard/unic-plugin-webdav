package webdav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	errNotFound    = errors.New("not found")
	errNotModified = errors.New("not modified")
	errTooLarge    = errors.New("response too large")
	errHTTPStatus  = errors.New("unexpected http status")
	errDirMissing  = errors.New("parent directory missing")
)

type rateLimitError struct {
	retryAfter time.Duration
}

func (*rateLimitError) Error() string { return "rate limited" }

// davClient is a minimal bounded WebDAV HTTP client supporting GET, PUT, and
// MKCOL over a persistent HTTP/2-capable connection pool.
type davClient struct {
	baseURL  *url.URL
	username string
	password string
	http     *http.Client
}

func newDAVClient(rawURL, username, password string, allowHTTP bool, timeout time.Duration) (*davClient, error) {
	u, err := validateEndpoint(rawURL, allowHTTP)
	if err != nil {
		return nil, err
	}
	// Jianguoyun's /dav/ root rejects direct file PUTs (HTTP 403); map the bare
	// root automatically to the standard /dav/SyncClipboard/ subdirectory.
	if strings.EqualFold(u.Hostname(), "dav.jianguoyun.com") {
		trimmed := strings.TrimRight(u.Path, "/")
		if trimmed == "" || trimmed == "/dav" {
			u.Path = "/dav/SyncClipboard/"
		}
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &davClient{
		baseURL:  u,
		username: username,
		password: password,
		http: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func validateEndpoint(raw string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid endpoint")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u, nil
	case "http":
		if allowHTTP || isLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, errors.New("insecure http endpoint")
	default:
		return nil, errors.New("unsupported scheme")
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *davClient) resolve(rel string) string {
	ref := &url.URL{Path: strings.TrimPrefix(rel, "/")}
	return c.baseURL.ResolveReference(ref).String()
}

func (c *davClient) newRequest(ctx context.Context, method, rel string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.resolve(rel), body)
	if err != nil {
		return nil, err
	}
	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	return req, nil
}

// get fetches a relative path with optional If-None-Match conditional header.
func (c *davClient) get(ctx context.Context, rel, etag string, limit int64) ([]byte, string, error) {
	req, err := c.newRequest(ctx, http.MethodGet, rel, http.NoBody)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		data, err := readBounded(resp.Body, limit)
		if err != nil {
			return nil, "", err
		}
		return data, resp.Header.Get("ETag"), nil
	case http.StatusNotModified:
		return nil, etag, errNotModified
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, "", errNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, "", &rateLimitError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, "", errHTTPStatus
	}
}

// put uploads bytes to a relative path.
func (c *davClient) put(ctx context.Context, rel, contentType string, data []byte) (string, error) {
	req, err := c.newRequest(ctx, http.MethodPut, rel, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.ContentLength = int64(len(data))
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return resp.Header.Get("ETag"), nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict:
		return "", errDirMissing
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		return "", &rateLimitError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		return "", errHTTPStatus
	}
}

// ensureDir sends MKCOL for a subdirectory (or the base directory when rel is
// empty), ignoring 405 Method Not Allowed when the collection already exists.
func (c *davClient) ensureDir(ctx context.Context, rel string) error {
	if rel != "" && !strings.HasSuffix(rel, "/") {
		rel += "/"
	}
	req, err := c.newRequest(ctx, "MKCOL", rel, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK, http.StatusNoContent, http.StatusMethodNotAllowed:
		return nil
	case http.StatusNotFound, http.StatusConflict:
		return errDirMissing
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return &rateLimitError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		return errHTTPStatus
	}
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return clampRetryAfter(time.Duration(secs) * time.Second)
	}
	if ts, err := http.ParseTime(raw); err == nil {
		if d := time.Until(ts); d > 0 {
			return clampRetryAfter(d)
		}
	}
	return 0
}

func clampRetryAfter(d time.Duration) time.Duration {
	const (
		minBackoff = 2 * time.Second
		maxBackoff = 60 * time.Second
	)
	if d < minBackoff {
		return minBackoff
	}
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, nil
}
