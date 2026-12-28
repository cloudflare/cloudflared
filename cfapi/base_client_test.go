package cfapi

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStatusCodeToErrorParsesJSONMediaTypeWithParams(t *testing.T) {
	c := &RESTClient{}
	body := `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`
	resp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"Content-Type": []string{"application/json; charset=UTF-8"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	err := c.statusCodeToError("list tunnels", resp)
	require.Error(t, err)
	require.Contains(t, err.Error(), "code: 10000")
	require.Contains(t, err.Error(), "Authentication error")
}

func TestStatusCodeToErrorFallsBackOnNonJSONOrInvalidContentType(t *testing.T) {
	c := &RESTClient{}
	resp := &http.Response{
		StatusCode: http.StatusNotFound,
		Header:     http.Header{"Content-Type": []string{"application/json; =invalid"}},
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	}

	err := c.statusCodeToError("get tunnel", resp)
	require.ErrorIs(t, err, ErrNotFound)
}
