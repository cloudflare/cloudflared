package telemetry

import (
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"
)

func TestInitHonorsDisabled(t *testing.T) {
	t.Setenv("SENTRY_DSN", "https://public@example.com/1")
	SetDisabled(true)
	t.Cleanup(func() { SetDisabled(false) })

	require.NoError(t, Init("invalid DSN", "test-release"))
	require.Nil(t, sentry.CurrentHub().Client())

	SetDisabled(false)
	require.Error(t, Init("invalid DSN", "test-release"))
}
