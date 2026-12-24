package tunnel

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	cfdflags "github.com/cloudflare/cloudflared/cmd/cloudflared/flags"
	"github.com/cloudflare/cloudflared/proxy"
)

func TestMetricsLabelsFlag(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		args    []string
		wantErr bool
	}{
		{name: "unset"},
		{name: "environment variable", env: "request.hostname,response.hostname"},
		{name: "comma-separated flag", args: []string{"--metrics-labels", "request.hostname,response.hostname"}},
		{name: "repeated flag", args: []string{"--metrics-labels", "request.hostname", "--metrics-labels", "response.hostname"}},
		{name: "unknown label", env: "request.hostname,request.path", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TUNNEL_METRICS_LABELS", test.env)
			var err error
			app := &cli.App{
				Flags: configureCloudflaredFlags(false),
				Action: func(c *cli.Context) error {
					err = proxy.RegisterRequestMetrics(prometheus.NewRegistry(), c.StringSlice(cfdflags.MetricsLabels))
					return nil
				},
			}
			require.NoError(t, app.Run(append([]string{"cloudflared"}, test.args...)))
			require.Equal(t, test.wantErr, err != nil, "%v", err)
		})
	}
}
