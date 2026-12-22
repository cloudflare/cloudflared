package telemetry

import (
	"sync/atomic"

	"github.com/getsentry/sentry-go"
)

var disabled atomic.Bool

// SetDisabled configures Sentry error reporting for the current process.
func SetDisabled(value bool) {
	disabled.Store(value)
}

// Disabled reports whether Sentry error reporting is disabled.
func Disabled() bool {
	return disabled.Load()
}

// Init initializes Sentry unless error reporting is disabled.
func Init(dsn, release string) error {
	if Disabled() {
		return nil
	}
	return sentry.Init(sentry.ClientOptions{
		Dsn:     dsn,
		Release: release,
	})
}
