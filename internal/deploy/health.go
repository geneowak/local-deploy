package deploy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// TCPDialer dials a TCP address on the remote host over an SSH tunnel.
type TCPDialer func(ctx context.Context, addr string) (net.Conn, error)

// PollOptions configures agentless HTTP health polling over an SSH tunnel.
type PollOptions struct {
	Port         int
	Path         string
	InitialDelay time.Duration
	Interval     time.Duration
	Timeout      time.Duration
	// Alive, if set, runs after each failed probe; an error ends polling at once, so a
	// container that crashed fails the deploy without waiting for Timeout (H-10).
	Alive func(context.Context) error
}

// PollHealth waits InitialDelay and repeatedly sends HTTP GET requests to
// `http://127.0.0.1:<Port><Path>` through dialTCP until HTTP 200 OK is returned
// or Timeout elapses.
func PollHealth(ctx context.Context, dialTCP TCPDialer, opts PollOptions) (time.Duration, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second
	}
	healthPath := opts.Path
	if healthPath == "" {
		healthPath = "/"
	}

	if opts.InitialDelay > 0 {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(opts.InitialDelay):
		}
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(reqCtx context.Context, _, addr string) (net.Conn, error) {
				return dialTCP(reqCtx, addr)
			},
		},
	}

	url := fmt.Sprintf("http://127.0.0.1:%d%s", opts.Port, healthPath)
	var lastFailure string

	for {
		latency, statusCode, probeErr := probeOnce(deadlineCtx, httpClient, url)
		if probeErr == nil && statusCode == http.StatusOK {
			return latency, nil
		}
		switch {
		case probeErr != nil && deadlineCtx.Err() != nil && lastFailure != "":
			// Our own deadline cut this probe short; the previous failure says more.
		case probeErr != nil:
			lastFailure = probeErr.Error()
		default:
			lastFailure = fmt.Sprintf("HTTP %d", statusCode)
		}
		if opts.Alive != nil && deadlineCtx.Err() == nil {
			if err := opts.Alive(deadlineCtx); err != nil {
				return 0, fmt.Errorf("%w (last health failure: %s)", err, lastFailure)
			}
		}

		select {
		case <-deadlineCtx.Done():
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("health check timed out after %s polling %s (last failure: %s)", opts.Timeout, url, lastFailure)
		case <-time.After(opts.Interval):
		}
	}
}

func probeOnce(ctx context.Context, client *http.Client, url string) (time.Duration, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, 0, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return time.Since(start), resp.StatusCode, nil
}
