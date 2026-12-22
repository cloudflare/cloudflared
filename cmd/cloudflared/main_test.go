package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/cloudflare/cloudflared/cmd/cloudflared/telemetry"
)

func TestNoTelemetryFlag(t *testing.T) {
	tests := []struct {
		name     string
		env      string
		unsetEnv bool
		args     []string
		disabled bool
	}{
		{name: "default", unsetEnv: true, args: []string{"cloudflared"}},
		{name: "flag", env: "false", args: []string{"cloudflared", "--no-telemetry"}, disabled: true},
		{name: "environment", env: "true", args: []string{"cloudflared"}, disabled: true},
		{name: "access flag", env: "false", args: []string{"cloudflared", "--no-telemetry", "access", "login"}, disabled: true},
		{name: "access environment", env: "true", args: []string{"cloudflared", "access", "login"}, disabled: true},
		{name: "tunnel flag", env: "false", args: []string{"cloudflared", "--no-telemetry", "tunnel", "run"}, disabled: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NO_TELEMETRY", test.env)
			if test.unsetEnv {
				require.NoError(t, os.Unsetenv("NO_TELEMETRY"))
			}
			telemetry.SetDisabled(false)
			t.Cleanup(func() { telemetry.SetDisabled(false) })

			ran := false
			checkTelemetry := func(_ *cli.Context) error {
				ran = true
				require.Equal(t, test.disabled, telemetry.Disabled())
				return nil
			}
			app := &cli.App{
				Flags:  []cli.Flag{noTelemetryFlag()},
				Before: configureTelemetry,
				Action: func(c *cli.Context) error {
					require.True(t, isEmptyInvocation(c))
					return checkTelemetry(c)
				},
				Commands: []*cli.Command{{
					Name: "access",
					Subcommands: []*cli.Command{{
						Name:   "login",
						Action: checkTelemetry,
					}},
				}, {
					Name: "tunnel",
					Subcommands: []*cli.Command{{
						Name:   "run",
						Action: checkTelemetry,
					}},
				}},
			}
			require.NoError(t, app.Run(test.args))
			require.True(t, ran)
		})
	}
}
