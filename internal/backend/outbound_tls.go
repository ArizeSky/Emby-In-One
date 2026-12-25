package backend

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"math/rand/v2"
	"net"

	utls "github.com/refraction-networking/utls"
)

// outboundHello names one of the two ClientHello shapes. Hills opens separate
// connections with different TLS stacks for its API and for the player.
type outboundHello int

const (
	apiHello outboundHello = iota
	videoHello
)

// acceptedSignatures are the TLS 1.2 handshake signatures we honour. The API
// hello advertises SHA-1 and SHA-224 because the real client does; a server that
// picks one is still refused, exactly as Go's own client would.
var acceptedSignatures = []utls.SignatureScheme{
	utls.PSSWithSHA256, utls.ECDSAWithP256AndSHA256, utls.Ed25519,
	utls.PSSWithSHA384, utls.PSSWithSHA512,
	utls.PKCS1WithSHA256, utls.PKCS1WithSHA384, utls.PKCS1WithSHA512,
	utls.ECDSAWithP384AndSHA384, utls.ECDSAWithP521AndSHA512,
}

// signatureAlgorithms writes extension 13 without telling uTLS, which would
// otherwise accept every advertised algorithm. See acceptedSignatures.
func signatureAlgorithms(data ...byte) utls.TLSExtension {
	return &utls.GenericExtension{Id: 13, Data: data}
}

func (h outboundHello) spec() *utls.ClientHelloSpec {
	points := &utls.SupportedPointsExtension{SupportedPoints: []byte{0}}
	modes := &utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}}
	versions := &utls.SupportedVersionsExtension{Versions: []uint16{utls.VersionTLS13, utls.VersionTLS12}}
	if h == videoHello {
		return &utls.ClientHelloSpec{
			CipherSuites: []uint16{
				0x1301, 0x1302, 0x1303, 0xc02b, 0xc02f, 0xc02c, 0xc030, 0xcca9,
				0xcca8, 0xc013, 0xc014, 0x009c, 0x009d, 0x002f, 0x0035,
			},
			CompressionMethods: []byte{0},
			Extensions: []utls.TLSExtension{
				&utls.SNIExtension{},
				&utls.ExtendedMasterSecretExtension{},
				&utls.RenegotiationInfoExtension{Renegotiation: utls.RenegotiateNever},
				&utls.SupportedCurvesExtension{Curves: []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384}},
				points,
				&utls.SessionTicketExtension{},
				&utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
				&utls.StatusRequestExtension{},
				signatureAlgorithms(0, 18, 4, 3, 8, 4, 4, 1, 5, 3, 8, 5, 5, 1, 8, 6, 6, 1, 2, 1),
				&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519}}},
				modes,
				versions,
				&utls.UtlsPaddingExtension{GetPaddingLen: utls.BoringPaddingStyle},
			},
		}
	}
	extensions := []utls.TLSExtension{
		points,
		&utls.StatusRequestExtension{},
		modes,
		signatureAlgorithms(0, 26, 2, 1, 2, 3, 4, 1, 4, 3, 5, 1, 5, 3, 6, 1, 6, 3, 8, 4, 8, 5, 8, 6, 8, 7, 8, 8),
		&utls.ExtendedMasterSecretExtension{},
		// Both shares are needed: uTLS cannot answer a retry that asks for the
		// hybrid group when only X25519 was offered.
		&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519MLKEM768}, {Group: utls.X25519}}},
		versions,
		&utls.SupportedCurvesExtension{Curves: []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384, utls.X25519MLKEM768}},
		&utls.SessionTicketExtension{},
		&utls.SNIExtension{},
		&utls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
	}
	// The real client shuffles these on every connection; a fixed order would be
	// a fingerprint of its own.
	rand.Shuffle(len(extensions), func(i, j int) { extensions[i], extensions[j] = extensions[j], extensions[i] })
	return &utls.ClientHelloSpec{
		CipherSuites:       []uint16{0x1302, 0x1301, 0x1303, 0xc02c, 0xc02b, 0xcca9, 0xc030, 0xc02f, 0xcca8, 0x00ff},
		CompressionMethods: []byte{0},
		Extensions:         extensions,
	}
}

// handshake takes ownership of conn. Certificate chain, host name and key sizes
// are verified by the standard rules.
func (h outboundHello) handshake(ctx context.Context, conn net.Conn, serverName string, roots *x509.CertPool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, outboundHandshakeTimeout)
	defer cancel()
	secure := utls.UClient(conn, &utls.Config{ServerName: serverName, RootCAs: roots}, utls.HelloCustom)
	err := secure.ApplyPreset(h.spec())
	if err == nil {
		err = secure.BuildHandshakeState()
	}
	if err == nil {
		secure.HandshakeState.Hello.SupportedSignatureAlgorithms = acceptedSignatures
		err = secure.HandshakeContext(ctx)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	state := secure.ConnectionState()
	return newOrderedTLSConn(secure, tls.ConnectionState{
		Version:                    state.Version,
		HandshakeComplete:          state.HandshakeComplete,
		CipherSuite:                state.CipherSuite,
		NegotiatedProtocol:         state.NegotiatedProtocol,
		NegotiatedProtocolIsMutual: true,
		ServerName:                 state.ServerName,
		PeerCertificates:           state.PeerCertificates,
		VerifiedChains:             state.VerifiedChains,
	}), nil
}
