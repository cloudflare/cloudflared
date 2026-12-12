package bootstrap

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

const (
	rootCAPath         = "/v1/root-ca"
	certificatePEMType = "CERTIFICATE"
)

// FetchRootCAs retrieves and validates the CF1 root CA bundle for the client's
// realm, retrying until a valid bundle is available or the context ends. The
// download uses the HTTP client's normal WebPKI trust.
func (c *Client) FetchRootCAs(ctx context.Context) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	if err := c.retryWithBackoff(ctx, operationRootCA, func(ctx context.Context) error {
		var err error
		certs, err = c.fetchRootCAs(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	return certs, nil
}

// fetchRootCAs downloads and parses the deployment-wide bundle in one attempt.
func (c *Client) fetchRootCAs(ctx context.Context) ([]*x509.Certificate, error) {
	requestURL, err := url.JoinPath(c.baseURL, rootCAPath)
	if err != nil {
		return nil, bootstrapErrorf(outcomeRequestSetupError, "join root CA bundle URL: %w", err)
	}

	// The Worker serves the same bundle for every tunnel in the deployment.
	// The GET has no request body and requires no authentication or content negotiation.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, bootstrapErrorf(outcomeRequestSetupError, "create root CA bundle request: %w", err)
	}

	data, err := c.fetchResponse(req)
	if err != nil {
		return nil, err
	}

	certs, err := parseRootCAs(data)
	if err != nil {
		return nil, bootstrapErrorf(outcomeInvalidResponse, "parse root CA bundle: %w", err)
	}
	return certs, nil
}

// parseRootCAs decodes one or more PEM CERTIFICATE blocks containing DER-encoded
// X.509 CA certificates.
func parseRootCAs(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	// The Worker serves the PEM file as-is, so ignore any extra whitespace
	// after the last certificate.
	for len(bytes.TrimSpace(data)) > 0 {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != certificatePEMType || len(block.Headers) != 0 {
			return nil, errors.New("invalid PEM certificate")
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse certificate: %w", err)
		}
		if !cert.BasicConstraintsValid || !cert.IsCA || cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil, errors.New("bundle contains a non-CA certificate")
		}

		certs = append(certs, cert)
		data = rest
	}

	if len(certs) == 0 {
		return nil, errors.New("bundle contains no certificates")
	}
	return certs, nil
}
