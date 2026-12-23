package source

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// attempts is how often in a row a request may fail before it is given up.
const attempts = 6

// maxWait bounds a wait a host asks for; rate limits use five-minute windows.
const maxWait = 310 * time.Second

var (
	retryDelay   = 2 * time.Second // doubles with each failure
	stallTimeout = time.Minute     // without a byte of a reply's body
)

// client has no overall timeout: model files take as long as they take.
var client = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = time.Minute
	return t
}()}

// get fetches target from byte offset from, waiting out rate limits and
// failures that may pass. The reply is 200, or 206 when from is not 0.
func get(target string, from int64) (*http.Response, error) {
	for failures := 1; ; failures++ {
		resp, err := send(target, from)
		var wait time.Duration
		if err == nil {
			status := resp.StatusCode
			if status == http.StatusOK || (status == http.StatusPartialContent && from > 0) {
				return resp, nil
			}
			wait = askedWait(resp.Header)
			err = statusError(target, resp)
			resp.Body.Close()
			if status != http.StatusTooManyRequests && status < 500 {
				return nil, err
			}
		}
		if failures == attempts {
			return nil, err
		}
		pause(failures, wait, err)
	}
}

// pause waits before the next attempt, as long as the host asked if that is
// longer.
func pause(failures int, asked time.Duration, cause error) {
	wait := max(asked, retryDelay<<(failures-1))
	if wait >= 10*time.Second {
		log.Printf("Waiting %s before trying again: %v", wait, cause)
	}
	time.Sleep(wait)
}

// askedWait reads Retry-After, or the reset time of an exhausted rate limit
// ("api";r=0;t=251), which Hugging Face sends.
func askedWait(h http.Header) time.Duration {
	seconds, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil {
		if _, reset, ok := strings.Cut(h.Get("Ratelimit"), ";r=0;t="); ok {
			seconds, _ = strconv.Atoi(reset)
		}
	}
	return min(time.Duration(max(seconds, 0))*time.Second, maxWait)
}

func statusError(target string, resp *http.Response) error {
	hint := ""
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		hint = " (a missing, private or gated repository, or an unknown revision)"
	case http.StatusTooManyRequests:
		hint = " (rate limited)"
	}
	return fmt.Errorf("%s returned %d%s", target, resp.StatusCode, hint)
}

// send makes one request. Reading the body fails once nothing has arrived for
// stallTimeout.
func send(target string, from int64) (*http.Response, error) {
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("User-Agent", "weightless-wl")
	if from > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &watched{resp.Body, time.AfterFunc(stallTimeout, cancel), cancel}
	return resp, nil
}

type watched struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
}

func (w *watched) Read(p []byte) (int, error) {
	n, err := w.ReadCloser.Read(p)
	w.timer.Reset(stallTimeout)
	return n, err
}

func (w *watched) Close() error {
	w.timer.Stop()
	defer w.cancel()
	return w.ReadCloser.Close()
}

// maxListing bounds one page of a file list.
const maxListing = 32 << 20

func getJSON(target string, out any) error {
	resp, err := get(target, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListing)).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}
	return nil
}
