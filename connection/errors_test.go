package connection

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerRegistrationErrorFromRPCPermanence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{
			name:          "registration request timeout is retryable",
			err:           context.DeadlineExceeded,
			wantPermanent: false,
		},
		{
			name:          "wrapped registration request timeout is retryable",
			err:           fmt.Errorf("register connection: %w", context.DeadlineExceeded),
			wantPermanent: false,
		},
		{
			name:          "rejection from the edge stays permanent",
			err:           errors.New("Unauthorized: bad secret"),
			wantPermanent: true,
		},
		{
			name:          "rate limit stays permanent",
			err:           errors.New(RateLimitExceededRegistrationCode),
			wantPermanent: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := serverRegistrationErrorFromRPC(tc.err)
			assert.Equal(t, tc.wantPermanent, got.Permanent)
			require.Error(t, got)
		})
	}
}
