// Package bootstrap retrieves tunnel metadata and edge trust bundles.
package bootstrap

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/cloudflare/cloudflared/credentials"
	"github.com/cloudflare/cloudflared/retry"
)

const (
	globalBaseURL = "https://api.cftunnel.com"
	fedBaseURL    = "https://api.fed.cftunnel.com"
	responseLimit = 64 * 1024
)

// Client fetches tunnel metadata and root CA bundles from the Tunnel Bootstrap Worker.
type Client struct {
	baseURL           string
	httpClient        *http.Client
	maxBackoffRetries uint
	log               *zerolog.Logger
}

// NewClient creates a client for the deployment specified by the tunnel
// credentials' endpoint. Endpoints other than Fed use the global deployment.
// maxBackoffRetries controls how far the retry delay can grow. Zero caps the
// delay at the base interval; it does not disable retries.
func NewClient(endpoint string, maxBackoffRetries uint, log *zerolog.Logger) *Client {
	baseURL := globalBaseURL
	if endpoint == credentials.FedEndpoint {
		baseURL = fedBaseURL
	}
	return newClient(baseURL, maxBackoffRetries, log)
}

// newClient creates a client with a specific base URL.
func newClient(baseURL string, maxBackoffRetries uint, log *zerolog.Logger) *Client {
	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		maxBackoffRetries: maxBackoffRetries,
		log:               log,
	}
}

// retryWithBackoff records each attempt and retries with capped exponential
// backoff until the operation succeeds or the context ends.
func (c *Client) retryWithBackoff(ctx context.Context, operation bootstrapOperation, invoke func(context.Context) error) error {
	backoff := retry.NewBackoff(c.maxBackoffRetries, retry.DefaultBaseTime, true)
	for ctx.Err() == nil {
		err := invoke(ctx)
		recordAttempt(ctx, operation, err)
		// The context may have ended during the attempt, even if it succeeded.
		if ctx.Err() != nil {
			break
		}
		if err == nil {
			return nil
		}
		c.log.Warn().Err(err).Msg("Bootstrap request failed; retrying")
		if !backoff.Backoff(ctx) {
			break
		}
	}
	// With unlimited retries, only the context can stop backoff.
	return ctx.Err()
}

// fetchResponse sends req and reads a size-limited HTTP 200 response body.
func (c *Client) fetchResponse(req *http.Request) ([]byte, error) {
	path := req.URL.Path
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, bootstrapErrorf(outcomeTransportError, "fetch %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, bootstrapErrorf(httpOutcome(resp.StatusCode), "%s returned HTTP %d", path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if err != nil {
		return nil, bootstrapErrorf(outcomeTransportError, "read %s: %w", path, err)
	}
	if len(data) > responseLimit {
		return nil, bootstrapErrorf(outcomeInvalidResponse, "%s response exceeds size limit", path)
	}
	return data, nil
}
