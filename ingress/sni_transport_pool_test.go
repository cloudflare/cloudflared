package ingress

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSNITransportPool(t *testing.T) {
	var serverNames []string
	pool := newSNITransportPool(func(serverName string) *http.Transport {
		serverNames = append(serverNames, serverName)
		return &http.Transport{}
	})

	a := pool.get("a.example.test")
	again := pool.get("a.example.test")
	assert.Same(t, a, again, "the same server name shares a transport")

	withPort := pool.get("a.example.test:8443")
	assert.Same(t, a, withPort, "the port is not part of the server name")

	b := pool.get("b.example.test")
	assert.NotSame(t, a, b, "different server names must not share a transport")

	assert.Equal(t, []string{"a.example.test", "b.example.test"}, serverNames)
}

func TestSNITransportPoolIsBounded(t *testing.T) {
	pool := newSNITransportPool(func(string) *http.Transport { return &http.Transport{} })
	for i := 0; i < maxSNITransports*2; i++ {
		pool.get(fmt.Sprintf("host-%d.example.test", i))
	}
	assert.LessOrEqual(t, len(pool.transports), maxSNITransports)
}
