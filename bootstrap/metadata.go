package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/cloudflare/cloudflared/client"
	"github.com/cloudflare/cloudflared/connection"
)

const (
	// POST /v1/bootstrap is defined by the tunnel-api-worker OpenAPI contract.
	bootstrapPath       = "v1/bootstrap"
	bootstrapClientType = "cloudflared"
	// ProbeSNIKey is the optional key in Response.SNI for startup connectivity probes.
	ProbeSNIKey = "probe"
)

type bootstrapRequest struct {
	Client bootstrapClient `json:"client"`
}

type bootstrapClient struct {
	Type        string `json:"type"`
	Version     string `json:"version"`
	OSArch      string `json:"os_arch"`
	ConnectorID string `json:"connector_id"`
}

// Regionalization contains the assigned region for a regionalized tunnel.
type Regionalization *struct {
	RegionKey     string `json:"region_key"`
	RegionShortID uint32 `json:"region_short_id"`
}

// Response contains the tunnel identity and current edge connection settings.
type Response struct {
	AccountTag      string            `json:"account_tag"`
	TunnelID        uuid.UUID         `json:"tunnel_id"`
	SNI             map[string]string `json:"sni"`
	Regionalization Regionalization   `json:"regionalization"`
}

// FetchMetadata fetches bootstrap metadata for the requested protocols, retrying until
// validation succeeds or the context is canceled.
func (c *Client) FetchMetadata(ctx context.Context, creds connection.Credentials, config *client.Config, protocols ...connection.Protocol) (*Response, error) {
	var metadata *Response
	if err := c.retryWithBackoff(ctx, operationMetadata, func(ctx context.Context) error {
		result, err := c.fetchMetadata(ctx, creds, config)
		if err != nil {
			return err
		}
		if err := result.Validate(creds, protocols...); err != nil {
			return err
		}
		metadata = result
		return nil
	}); err != nil {
		return nil, err
	}
	return metadata, nil
}

// fetchMetadata fetches and decodes bootstrap metadata using the tunnel credentials.
func (c *Client) fetchMetadata(ctx context.Context, creds connection.Credentials, config *client.Config) (*Response, error) {
	token, err := connection.TunnelToken(creds).Encode()
	if err != nil {
		return nil, bootstrapErrorf(outcomeTokenEncodeError, "encode bootstrap tunnel token: %w", err)
	}
	body, err := json.Marshal(bootstrapRequest{
		Client: bootstrapClient{
			Type:        bootstrapClientType,
			Version:     config.Version,
			OSArch:      config.Arch,
			ConnectorID: config.ConnectorID.String(),
		},
	})
	if err != nil {
		return nil, bootstrapErrorf(outcomeRequestSetupError, "encode bootstrap request: %w", err)
	}
	requestURL, err := url.JoinPath(c.baseURL, bootstrapPath)
	if err != nil {
		return nil, bootstrapErrorf(outcomeRequestSetupError, "join bootstrap URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(body))
	if err != nil {
		return nil, bootstrapErrorf(outcomeRequestSetupError, "create bootstrap request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", fmt.Sprintf("cloudflared/%s", config.Version))
	req.Header.Set("Authorization", "Bearer "+token)
	data, err := c.fetchResponse(req)
	if err != nil {
		return nil, err
	}
	var result Response
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, bootstrapErrorf(outcomeInvalidResponse, "decode bootstrap response: %w", err)
	}
	return &result, nil
}

// Validate checks the tunnel identity and the SNI for each requested protocol.
// With no protocols specified, it checks the QUIC SNI.
func (r *Response) Validate(creds connection.Credentials, protocols ...connection.Protocol) error {
	if r == nil {
		return &attemptError{outcome: outcomeValidationError, err: errors.New("bootstrap response is missing")}
	}
	if r.AccountTag != creds.AccountTag || r.TunnelID != creds.TunnelID {
		return &attemptError{outcome: outcomeValidationError, err: errors.New("bootstrap identity does not match tunnel")}
	}
	if len(protocols) == 0 {
		protocols = []connection.Protocol{connection.QUIC}
	}
	for _, protocol := range protocols {
		if r.SNI[protocol.String()] == "" {
			return bootstrapErrorf(outcomeValidationError, "bootstrap response is missing %s SNI", strings.ToUpper(protocol.String()))
		}
	}
	return nil
}
