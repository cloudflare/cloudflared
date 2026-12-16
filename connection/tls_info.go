package connection

import (
	"crypto/mldsa"
	"crypto/tls"
)

// TLSInfo describes the negotiated key exchange and the edge leaf's signing key.
type TLSInfo struct {
	KeyExchange        string
	SignatureAlgorithm string
}

func edgeTLSInfo(state *tls.ConnectionState) TLSInfo {
	info := TLSInfo{KeyExchange: "unknown", SignatureAlgorithm: "unknown"}
	if state == nil || !state.HandshakeComplete {
		return info
	}
	if state.CurveID != 0 {
		info.KeyExchange = state.CurveID.String()
	}
	if len(state.PeerCertificates) != 0 {
		leaf := state.PeerCertificates[0]
		// Go does not expose the CertificateVerify signature scheme. Use the
		// leaf key, not the issuer's signature on the leaf certificate.
		if key, ok := leaf.PublicKey.(*mldsa.PublicKey); ok {
			info.SignatureAlgorithm = key.Parameters().String()
		} else {
			info.SignatureAlgorithm = leaf.PublicKeyAlgorithm.String()
		}
	}
	return info
}
