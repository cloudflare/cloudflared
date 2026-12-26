package tlsconfig

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateTunnelConfig(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		caCert string
	}{
		{name: "custom CA", caCert: "testcert.pem"},
		{name: "default roots", caCert: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tlsConfig, err := CreateTunnelConfig(tc.caCert, "edge.example.com")
			require.NoError(t, err)
			assert.Equal(t, "edge.example.com", tlsConfig.ServerName)
			assert.Equal(t, uint16(tls.VersionTLS13), tlsConfig.MinVersion)
			assert.NotNil(t, tlsConfig.RootCAs)
			assert.Empty(t, tlsConfig.CurvePreferences)
		})
	}
}

func TestCreateTunnelConfigRequiresServerName(t *testing.T) {
	t.Parallel()

	_, err := CreateTunnelConfig("testcert.pem", "")
	assert.EqualError(t, err, "either ServerName or InsecureSkipVerify must be specified in the tls.Config")
}
