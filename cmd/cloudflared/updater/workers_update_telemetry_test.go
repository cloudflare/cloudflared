package updater

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/cmd/cloudflared/telemetry"
)

func TestChecksumMatchSkipsSentryWhenTelemetryDisabled(t *testing.T) {
	var events atomic.Int32
	sentryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		events.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sentryServer.Close()

	dsn := strings.Replace(sentryServer.URL, "http://", "http://public@", 1) + "/1"
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		Dsn:       dsn,
		Transport: sentry.NewHTTPSyncTransport(),
	}))
	t.Cleanup(func() { sentry.CurrentHub().BindClient(nil) })
	require.NotNil(t, sentry.CurrentHub().Client())

	data := []byte("unchanged binary")
	checksum := fmt.Sprintf("%x", sha256.Sum256(data))
	originalChecksum := buildInfo.Checksum
	buildInfo.Checksum = checksum
	t.Cleanup(func() { buildInfo.Checksum = originalChecksum })

	downloadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write(data)
		if err != nil {
			t.Errorf("write update data: %v", err)
		}
	}))
	defer downloadServer.Close()

	telemetry.SetDisabled(true)
	t.Cleanup(func() { telemetry.SetDisabled(false) })

	version := NewWorkersVersion(downloadServer.URL, "test", checksum, filepath.Join(t.TempDir(), "cloudflared"), "", false)
	err := version.Apply()
	require.ErrorContains(t, err, "checksum validation matches currently running process")
	require.Zero(t, events.Load())
}
