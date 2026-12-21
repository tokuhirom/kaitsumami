// Package safehttp fetches URLs that come from podcast feeds or the add
// form, i.e. untrusted input: it refuses to connect to private addresses and
// bounds redirects, body sizes and time.
package safehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// maxRedirects is higher than a feed reader would need: podcast audio is
// routinely chained through several measurement prefixes.
const maxRedirects = 10

const getTimeout = 60 * time.Second

// StatusError is a non-2xx response.
type StatusError struct {
	StatusCode int
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d", e.StatusCode) }

// ErrTooLarge is returned when a body exceeds the caller's limit.
var ErrTooLarge = errors.New("safehttp: response is too large")

// Client performs guarded GET requests.
type Client struct {
	http      *http.Client
	userAgent string
}

// New builds a Client. allowPrivate turns the address guard off and is only
// meant for tests and local experiments.
func New(userAgent string, allowPrivate bool) *Client {
	dial := safeDialContext()
	if allowPrivate {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	return &Client{
		userAgent: userAgent,
		http: &http.Client{
			Transport: &http.Transport{
				// No proxy on purpose: behind one, the dialer would only
				// see the proxy's address and the guard would be blind.
				DialContext:           dial,
				MaxIdleConnsPerHost:   2,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				ForceAttemptHTTP2:     true,
			},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > maxRedirects {
					return fmt.Errorf("stopped after %d redirects", maxRedirects)
				}
				return checkURL(req.URL)
			},
		},
	}
}

func checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("safehttp: unsupported scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("safehttp: URL has no host")
	}
	return nil
}

// Options customizes one Get.
type Options struct {
	Accept       string
	ETag         string
	LastModified string
	MaxBytes     int64
}

// Response is a fully read response. NotModified responses have no Body.
type Response struct {
	NotModified  bool
	Body         []byte
	ContentType  string
	ETag         string
	LastModified string
	FinalURL     string
}

func (c *Client) do(ctx context.Context, target string, opts Options) (*http.Response, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("safehttp: parse url: %w", err)
	}
	if err := checkURL(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("safehttp: build request: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	if opts.Accept != "" {
		req.Header.Set("Accept", opts.Accept)
	}
	if opts.ETag != "" {
		req.Header.Set("If-None-Match", opts.ETag)
	}
	if opts.LastModified != "" {
		req.Header.Set("If-Modified-Since", opts.LastModified)
	}
	return c.http.Do(req)
}

// Get fetches target into memory. Any status other than 2xx and 304 is a
// *StatusError.
func (c *Client) Get(ctx context.Context, target string, opts Options) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, getTimeout)
	defer cancel()

	resp, err := c.do(ctx, target, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	out := &Response{
		NotModified:  resp.StatusCode == http.StatusNotModified,
		ContentType:  resp.Header.Get("Content-Type"),
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		FinalURL:     resp.Request.URL.String(),
	}
	if out.NotModified {
		return out, nil
	}
	if resp.StatusCode/100 != 2 {
		return nil, &StatusError{StatusCode: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, opts.MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("safehttp: read body: %w", err)
	}
	if int64(len(body)) > opts.MaxBytes {
		return nil, ErrTooLarge
	}
	out.Body = body
	return out, nil
}

// Download streams target to destPath, failing with ErrTooLarge past
// maxBytes. The caller bounds the time with ctx.
func (c *Client) Download(ctx context.Context, target, destPath string, maxBytes int64) error {
	resp, err := c.do(ctx, target, Options{})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return &StatusError{StatusCode: resp.StatusCode}
	}
	if resp.ContentLength > maxBytes {
		return ErrTooLarge
	}

	f, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("safehttp: create %s: %w", destPath, err)
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("safehttp: download: %w", err)
	}
	if n > maxBytes {
		return ErrTooLarge
	}
	return nil
}
