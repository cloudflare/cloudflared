package ingress

import (
	"net"
	"net/http"
	"sync"
)

// maxSNITransports bounds the number of per-server-name transports kept for one origin service. The server name comes
// from the eyeball's Host header, so without a bound a client could make cloudflared accumulate transports.
const maxSNITransports = 256

// sniTransportPool keeps one http.Transport, and therefore one origin connection pool, for each TLS server name.
//
// net/http pools connections by scheme and address only, so a single transport cannot be used to send different SNI
// values to the same origin address: an idle connection dialed for one server name would be reused for another.
type sniTransportPool struct {
	newTransport func(serverName string) *http.Transport

	mu         sync.Mutex
	transports map[string]*http.Transport
}

func newSNITransportPool(newTransport func(serverName string) *http.Transport) *sniTransportPool {
	return &sniTransportPool{
		newTransport: newTransport,
		transports:   make(map[string]*http.Transport),
	}
}

// get returns the transport for the server name derived from host (a Host header value, possibly with a port).
func (p *sniTransportPool) get(host string) *http.Transport {
	serverName := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		serverName = h
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if t, ok := p.transports[serverName]; ok {
		return t
	}
	if len(p.transports) >= maxSNITransports {
		// Evict one entry. Requests already using it finish normally; their connections then go back to the evicted
		// transport's idle pool and are closed after keepAliveTimeout.
		for name, old := range p.transports {
			old.CloseIdleConnections()
			delete(p.transports, name)
			break
		}
	}
	t := p.newTransport(serverName)
	p.transports[serverName] = t
	return t
}
