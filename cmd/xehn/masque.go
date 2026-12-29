package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"time"

	connectip "github.com/Diniboy1123/connect-ip-go"
	"github.com/Diniboy1123/usque/api"
	"github.com/amnezia-vpn/amneziawg-go/tun"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/yosida95/uritemplate/v3"
)

// Values the official client uses, copied from Diniboy1123/usque (internal/, so
// not importable). The SNI never matches the endpoint address, which is why
// usque pins the peer's public key instead of verifying the certificate.
const (
	masqueConnectURI = "https://cloudflareaccess.com"
	masqueDefaultSNI = "consumer-masque.cloudflareclient.com"
	// Keepalive sits below the common NAT idle timeout (30-120s) with room to
	// spare: 20s is the value Cloudflare's own client converges on, and it is
	// what keeps a quiet tunnel from being silently dropped by the middlebox.
	masqueKeepalive = 20 * time.Second
	// The QUIC session outlives one request: idle timeout starts generous and
	// ADAPTS. A 5s ceiling (the old value) meant a tunnel died whenever the
	// page went quiet for a moment, and every death re-handshaked from zero —
	// the "connected, then nothing loads" pattern.
	masqueIdleBase = 30 * time.Second
	masqueIdleMax  = 120 * time.Second
	// Cloudflare never signs the client certificate: it only carries the key
	// enrolled through the API, and that enrolment is the whole authentication.
	masqueCertLifetime = 24 * time.Hour
	// Headroom over the MTU so an oversized frame is read rather than truncated.
	masqueReadBuf = tunnelMTU + 128
	// The same endpoint with the same SNI answers on one attempt and times out on
	// the next, so a single failure says nothing. Measured on a filtered network,
	// same endpoints and same SNI: one try scored 1-3 of 14 working, three tries
	// scored 11-13. Below this the scan reports mostly false negatives.
	masqueDefaultAttempts = 3
)

// MASQUE is served from the ::1 and ::2 of each block, not from the WireGuard
// pools: measured, every other address in 162.159.198.0/24 and every wg pool
// address answers QUIC but rejects the TLS handshake outright. v6 has two such
// blocks and so four addresses - 16 random addresses sampled out of either /120
// answered nothing, while all four of these worked (20-21 of 28 ip:port pairs,
// the usual flap), reproduced on two hosts in different regions.
var (
	masquePoolsV4 = []netip.Prefix{
		netip.MustParsePrefix("162.159.198.1/32"),
		netip.MustParsePrefix("162.159.198.2/32"),
	}
	masquePoolsV6 = []netip.Prefix{
		netip.MustParsePrefix("2606:4700:103::1/128"),
		netip.MustParsePrefix("2606:4700:103::2/128"),
		netip.MustParsePrefix("2606:4700:104::1/128"),
		netip.MustParsePrefix("2606:4700:104::2/128"),
	}
)

// CONNECT-IP over TCP+TLS/HTTP2 is Cloudflare's own fallback transport, and the
// QUIC measurement above says nothing about it: usque defaults to 162.159.198.2
// and documents no v6 address at all
// (https://github.com/Diniboy1123/usque/wiki/HTTP-2-support). How much of these
// ranges answers over TCP is what -p masque-h2 measures.
var (
	masqueH2PoolsV4 = []netip.Prefix{
		netip.MustParsePrefix("162.159.198.0/24"),
		netip.MustParsePrefix("162.159.199.0/24"),
	}
	// The v6 side is two whole /48s, not the /120 the QUIC addresses sit in: every
	// sampled ip:port pair worked across both, on two hosts in different regions.
	// The neighbouring blocks are dead on both - 101, 102 (Zero Trust), 105, 106
	// and the wg pools - so the range really is these two.
	masqueH2PoolsV6 = []netip.Prefix{
		netip.MustParsePrefix("2606:4700:103::/48"),
		netip.MustParsePrefix("2606:4700:104::/48"),
	}
)

// The API hands this list out per account, but it is the same everywhere and
// usque's own config.json has no port field at all, so it is a constant.
var masqueEndpointPorts = []int{443, 4443, 8443, 4500, 500, 1701, 8095}

// Every address times every port, the same count for either family - what one
// find-sni round probes, and how wide its tunnel pool defaults to so the round
// is a single batch.
var masqueRoundTargets = len(masquePoolsV4) * len(masqueEndpointPorts)

// Set by applyAccount, like warpPrivateKey for the WireGuard family.
var masqueAcct *masqueAccount

// Adaptive idle timeout, in the spirit of the official client's "increase idle
// timeout on unhealthy disconnect / reset on healthy disconnect".
//
//	A connection that dies while idle is a path problem (NAT mapping reaped,
//	Wi-Fi sleep), and reconnecting on the same short budget just reproduces the
//	same death. Raising the ceiling keeps a quiet session alive longer; a
//	session that then survives a healthy while proves the path is fine again
//	and the ceiling drops back to base, so a genuinely dead path still fails
//	fast instead of hanging on for two minutes.
var (
	masqueIdleMu   sync.Mutex
	masqueIdleCur  = masqueIdleBase
	masqueFastFail = 4 * time.Second // per-attempt handshake ceiling (Gool.txt P0)
)

func masqueIdleTimeout() time.Duration {
	masqueIdleMu.Lock()
	defer masqueIdleMu.Unlock()
	return masqueIdleCur
}

// noteMasqueUnhealthy raises the idle ceiling after a session died mid-flight.
func noteMasqueUnhealthy() {
	masqueIdleMu.Lock()
	defer masqueIdleMu.Unlock()
	next := masqueIdleCur + masqueIdleCur/2
	if next > masqueIdleMax {
		next = masqueIdleMax
	}
	masqueIdleCur = next
}

// noteMasqueHealthy drops it back after a session proved it can carry traffic.
func noteMasqueHealthy() {
	masqueIdleMu.Lock()
	defer masqueIdleMu.Unlock()
	masqueIdleCur = masqueIdleBase
}

// -masque-attempts overrides this.
var masqueAttempts = masqueDefaultAttempts

// -masque-sni overrides this. The endpoint never matches the SNI anyway and the
// peer is pinned by public key, so the name is free to be anything DPI lets
// through - the MASQUE equivalent of the AmneziaWG init packet.
var masqueSNI = masqueDefaultSNI

// The MASQUE flow lives on its own API version with its own client headers, and
// registers in two steps: POST /reg mints a device the same way the Android
// client does, PATCH /reg/{id} swaps its key for an ECDSA one and switches the
// tunnel type. Done through warpscout's own doJSON rather than usque's api
// package so -proxy, -interface and the tunnel fallback keep working.
const (
	masqueRegURL           = "https://api.cloudflareclient.com/v0a4471/reg"
	masqueClientVersion    = "a-6.35-4471"
	masqueUserAgent        = "WARP for Android"
	masqueKeyType          = "secp256r1"
	masqueTunnelType       = "masque"
	masqueRegKeyType       = "curve25519"
	masqueRegTunnelType    = "wireguard"
	masqueRegModel         = "PC"
	masqueRegLocale        = "en_US"
	masqueRegDeviceName    = "warpscout"
	masqueRegOSVersion     = "10"
	masqueRegSerialNumLen  = 8
	masqueRegPlaceholderKB = 32
)

type masqueRegResp struct {
	ID     string `json:"id"`
	Token  string `json:"token"`
	Config struct {
		Peers []struct {
			PublicKey string `json:"public_key"`
		} `json:"peers"`
		Interface struct {
			Addresses struct {
				V4 string `json:"v4"`
				V6 string `json:"v6"`
			} `json:"addresses"`
		} `json:"interface"`
	} `json:"config"`
}

func randomB64(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf), nil
}

func registerMasque(ctx context.Context, client *http.Client) (*masqueAccount, error) {
	// The first registration must look like a stock WireGuard enrolment - the
	// key here is a throwaway the API only checks the shape of.
	placeholder, err := randomB64(masqueRegPlaceholderKB)
	if err != nil {
		return nil, err
	}
	serial, err := randomB64(masqueRegSerialNumLen)
	if err != nil {
		return nil, err
	}
	body, err := doJSONAs(ctx, client, http.MethodPost, masqueRegURL, "",
		masqueUserAgent, masqueClientVersion, map[string]any{
			"key":           placeholder,
			"install_id":    "",
			"fcm_token":     "",
			"tos":           time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
			"model":         masqueRegModel,
			"serial_number": serial,
			"os_version":    masqueRegOSVersion,
			"key_type":      masqueRegKeyType,
			"tunnel_type":   masqueRegTunnelType,
			"locale":        masqueRegLocale,
		})
	if err != nil {
		return nil, fmt.Errorf("POST /reg: %w", err)
	}
	var first masqueRegResp
	if err := json.Unmarshal(body, &first); err != nil {
		return nil, fmt.Errorf("parse masque reg response: %w", err)
	}
	if first.ID == "" || first.Token == "" {
		return nil, fmt.Errorf("masque reg response missing id or token")
	}

	privDER, pubDER, err := genECKeyPair()
	if err != nil {
		return nil, err
	}
	body, err = doJSONAs(ctx, client, http.MethodPatch, masqueRegURL+"/"+first.ID, first.Token,
		masqueUserAgent, masqueClientVersion, map[string]string{
			"key":         base64.StdEncoding.EncodeToString(pubDER),
			"key_type":    masqueKeyType,
			"tunnel_type": masqueTunnelType,
			"name":        masqueRegDeviceName,
		})
	if err != nil {
		return nil, fmt.Errorf("PATCH /reg/%s: %w", first.ID, err)
	}
	var enrolled masqueRegResp
	if err := json.Unmarshal(body, &enrolled); err != nil {
		return nil, fmt.Errorf("parse masque enrol response: %w", err)
	}
	if len(enrolled.Config.Peers) == 0 || enrolled.Config.Peers[0].PublicKey == "" {
		return nil, fmt.Errorf("masque enrol response missing peer public key")
	}
	return &masqueAccount{
		ID:            first.ID,
		Token:         first.Token,
		PrivateKey:    base64.StdEncoding.EncodeToString(privDER),
		PeerPublicKey: enrolled.Config.Peers[0].PublicKey,
		IPv4:          enrolled.Config.Interface.Addresses.V4,
		IPv6:          enrolled.Config.Interface.Addresses.V6,
	}, nil
}

func genECKeyPair() (privDER, pubDER []byte, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if privDER, err = x509.MarshalECPrivateKey(priv); err != nil {
		return nil, nil, err
	}
	if pubDER, err = x509.MarshalPKIXPublicKey(&priv.PublicKey); err != nil {
		return nil, nil, err
	}
	return privDER, pubDER, nil
}

func selfSignedCert(priv *ecdsa.PrivateKey) ([][]byte, error) {
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(0),
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(masqueCertLifetime),
	}, &x509.Certificate{}, &priv.PublicKey, priv)
	if err != nil {
		return nil, err
	}
	return [][]byte{der}, nil
}

func (a masqueAccount) tlsConfig() (*tls.Config, error) {
	privDER, err := base64.StdEncoding.DecodeString(a.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("masque private key: %w", err)
	}
	priv, err := x509.ParseECPrivateKey(privDER)
	if err != nil {
		return nil, fmt.Errorf("masque private key: %w", err)
	}
	block, _ := pem.Decode([]byte(a.PeerPublicKey))
	if block == nil {
		return nil, fmt.Errorf("masque peer public key is not PEM")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("masque peer public key: %w", err)
	}
	peerPub, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("masque peer public key is not ECDSA")
	}
	cert, err := selfSignedCert(priv)
	if err != nil {
		return nil, err
	}
	return api.PrepareTlsConfig(priv, peerPub, cert, masqueSNI, false)
}

func (a masqueAccount) localAddrs() ([]netip.Addr, error) {
	var out []netip.Addr
	for _, s := range []string{a.IPv4, a.IPv6} {
		if addr, err := netip.ParseAddr(s); err == nil {
			out = append(out, addr)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("masque account carries no interface address")
	}
	return out, nil
}

// MASQUE has no wg-style .conf, so -conf writes the config.json usque reads.
// The endpoint the scan picked goes in as the v4 or v6 endpoint depending on its
// own family; the other one is left as usque's own default.
// usque reads the HTTP/2 endpoint from its own field pair, so an h2 run fills
// those and leaves the QUIC ones at their defaults.
type usqueConf struct {
	PrivateKey     string `json:"private_key"`
	EndpointV4     string `json:"endpoint_v4"`
	EndpointV6     string `json:"endpoint_v6"`
	EndpointH2V4   string `json:"endpoint_h2_v4,omitempty"`
	EndpointH2V6   string `json:"endpoint_h2_v6,omitempty"`
	EndpointPubKey string `json:"endpoint_pub_key"`
	ID             string `json:"id"`
	AccessToken    string `json:"access_token"`
	IPv4           string `json:"ipv4"`
	IPv6           string `json:"ipv6"`
}

func renderMasqueConf(endpoint string, h2 bool) ([]byte, error) {
	if masqueAcct == nil {
		return nil, fmt.Errorf("no MASQUE device in the account file")
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("endpoint %q: %w", endpoint, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil, fmt.Errorf("endpoint %q: %w", endpoint, err)
	}
	c := usqueConf{
		PrivateKey:     masqueAcct.PrivateKey,
		EndpointV4:     masquePoolsV4[len(masquePoolsV4)-1].Addr().String(),
		EndpointV6:     masquePoolsV6[len(masquePoolsV6)-1].Addr().String(),
		EndpointPubKey: masqueAcct.PeerPublicKey,
		ID:             masqueAcct.ID,
		AccessToken:    masqueAcct.Token,
		IPv4:           masqueAcct.IPv4,
		IPv6:           masqueAcct.IPv6,
	}
	switch {
	case h2 && addr.Is4():
		c.EndpointH2V4 = host
	case h2:
		c.EndpointH2V6 = host
	case addr.Is4():
		c.EndpointV4 = host
	default:
		c.EndpointV6 = host
	}
	return json.MarshalIndent(c, "", "  ")
}

// The netstack side outlives any single peer: handshake swaps the CONNECT-IP
// connection underneath it, exactly like IpcSet swaps the WireGuard peer.
type masqueTunnel struct {
	*ipStack
	dev    tun.Device
	tlsCfg *tls.Config
	h2     bool

	mu   sync.Mutex
	conn *connectip.Conn
	drop func()
	// peer is the endpoint the live connection belongs to: a second handshake
	// against the same peer is wasted work, a different one is a real swap.
	peer string
}

// samePeer reports whether the live connection already serves this endpoint.
func (t *masqueTunnel) samePeer(endpoint string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn != nil && t.peer == endpoint
}

// quic-go and connect-ip-go write straight to the standard logger - a receive
// buffer warning, then a line per closed stream, and every endpoint swap closes
// one. warpscout never uses that logger itself, so the whole thing is muted
// rather than left to scribble over the live dashboard.
var muteLibLog sync.Once

func newMasqueTunnel(h2 bool) (*masqueTunnel, error) {
	muteLibLog.Do(func() {
		// Only mute stderr in CLI/TUI runs so GUI file logging stays intact.
		if log.Writer() == os.Stderr {
			log.SetOutput(io.Discard)
		}
	})
	if masqueAcct == nil {
		return nil, fmt.Errorf("no MASQUE device in the account file: run \"xehn register\" again")
	}
	tlsCfg, err := masqueAcct.tlsConfig()
	if err != nil {
		return nil, err
	}
	local, err := masqueAcct.localAddrs()
	if err != nil {
		return nil, err
	}
	mtu := tunnelMTU
	if outer != nil {
		mtu = tunnelMTU - nestedOverhead
	}
	dev, stack, err := newIPStack(local, mtu)
	if err != nil {
		return nil, err
	}

	t := &masqueTunnel{ipStack: stack, dev: dev, tlsCfg: tlsCfg, h2: h2}
	go t.pumpOut()
	return t, nil
}

func (t *masqueTunnel) ports() []int    { return masqueEndpointPorts }
func (t *masqueTunnel) attempts() int   { return masqueAttempts }
func (t *masqueTunnel) stack() *ipStack { return t.ipStack }

func (t *masqueTunnel) Close() {
	t.dropPeer()
	t.dev.Close()
}

func (t *masqueTunnel) dropPeer() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.drop != nil {
		t.drop()
		t.drop = nil
	}
	t.conn = nil
	t.peer = ""
}

func (t *masqueTunnel) currentConn() *connectip.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn
}

// One reader for the whole tunnel: the netstack device is reused across peers,
// so a per-peer reader would be left blocked in dev.Read after a swap.
func (t *masqueTunnel) pumpOut() {
	buf := make([]byte, masqueReadBuf)
	bufs := [][]byte{buf}
	sizes := []int{0}
	for {
		if _, err := t.dev.Read(bufs, sizes, 0); err != nil {
			return
		}
		conn := t.currentConn()
		if conn == nil {
			continue
		}
		if _, err := conn.WritePacket(buf[:sizes[0]]); err != nil {
			continue
		}
	}
}

func (t *masqueTunnel) pumpIn(ctx context.Context, conn *connectip.Conn) {
	buf := make([]byte, masqueReadBuf)
	for ctx.Err() == nil {
		n, err := conn.ReadPacket(buf, true)
		if err != nil {
			return
		}
		if _, err := t.dev.Write([][]byte{buf[:n]}, 0); err != nil {
			return
		}
	}
}

// ConnectTunnel dispatches on the address type, not on the useHTTP2 flag alone:
// HTTP/2 needs a TCPAddr and HTTP/3 a UDPAddr.
func (t *masqueTunnel) resolveEndpoint(endpoint string) (net.Addr, error) {
	host, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}
	// An IP literal never touches the resolver: that is the normal case (the
	// pools are addresses), and it must stay allocation- and DNS-free.
	addr, err := resolveFast(context.Background(), host)
	if err != nil {
		return nil, err
	}
	if t.h2 {
		return &net.TCPAddr{IP: net.IP(addr.AsSlice()), Port: port}, nil
	}
	return &net.UDPAddr{IP: net.IP(addr.AsSlice()), Port: port}, nil
}

// resolveFast turns a host into one address, asking for both families in
// parallel (Gool.txt P0: "并行 DNS + Happy Eyeballs"). Go's LookupNetIP issues
// the A and AAAA queries concurrently, which is the part that matters on a
// network where one family is black-holed; the system resolver is serial and
// can spend 20-30s on the dead one before answering.
//
// IPv4 is preferred when both answer: the endpoint pools are v4 by default, and
// a v6-only path through a home router is the far more common failure.
func resolveFast(ctx context.Context, host string) (netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return a, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		if err == nil {
			err = fmt.Errorf("no address for %s", host)
		}
		return netip.Addr{}, err
	}
	best := addrs[0]
	for _, a := range addrs {
		if a.Is4() {
			best = a
			break
		}
	}
	return best, nil
}

// A successful dial is the MASQUE equivalent of the WireGuard handshake, but a
// weaker signal: measured on a filtered network, every endpoint dialled and only
// two passed data, so callers must still verify with /meta or a ping.
func (t *masqueTunnel) handshake(ctx context.Context, endpoint string, timeout time.Duration) bool {
	// Session reuse, the client-side half of "reuse the CID/session instead of
	// a full handshake": asking the same peer for a second tunnel while the
	// first is still up only costs a fresh CONNECT-IP exchange (and, on a
	// filtered path, another chance to be dropped).
	if t.samePeer(endpoint) {
		return true
	}
	t.dropPeer()

	// Fast-fail: a per-attempt ceiling in the 3-5s band (6s when nested inside
	// an outer tunnel because QUIC+CONNECT-IP crosses two WAN hops). The old
	// behaviour inherited whatever the caller passed, which for a chained scan
	// is the whole scan budget — one dark endpoint could eat it.
	fastFail := masqueFastFail
	if outer != nil {
		fastFail = 6 * time.Second
	}
	if timeout > fastFail {
		timeout = fastFail
	}
	if timeout < time.Second {
		timeout = time.Second
	}

	remote, err := t.resolveEndpoint(endpoint)
	if err != nil {
		noteMasqueUnhealthy()
		return false
	}
	// The deadline may only bound the dial: over HTTP/2 the CONNECT-IP stream is
	// one long-lived request carried by this very context, so a WithTimeout - or
	// the usual defer cancel() - kills the tunnel the moment the dial returns.
	dialCtx, cancelDial := context.WithCancel(ctx)
	dialDeadline := time.AfterFunc(timeout, cancelDial)
	qcfg := masqueQUICConfig(timeout)
	var (
		udpConn io.Closer
		qtr     *quic.Transport
		qconn   *quic.Conn
		tr      *http3.Transport
		conn    *connectip.Conn
	)
	if outer != nil && !t.h2 {
		// Dial the inner MASQUE endpoint through the outer netstack rather than
		// escaping straight to the host's UDP socket.
		ua, _ := remote.(*net.UDPAddr)
		udpConn, qtr, qconn, tr, conn, err = connectNestedMasque(dialCtx, outer, t.tlsCfg, qcfg, ua)
	} else {
		var rawUDP *net.UDPConn
		rawUDP, tr, conn, _, err = api.ConnectTunnel(dialCtx, t.tlsCfg, qcfg, masqueConnectURI, remote, t.h2)
		if rawUDP != nil {
			udpConn = rawUDP
		}
	}
	if err != nil || !dialDeadline.Stop() {
		cancelDial()
		closeMasqueTransport(udpConn, qtr, qconn, tr, conn)
		noteMasqueUnhealthy()
		return false
	}

	pumpCtx, cancelPump := context.WithCancel(context.Background())
	go t.pumpIn(pumpCtx, conn)

	t.mu.Lock()
	t.conn = conn
	t.peer = endpoint
	t.drop = func() {
		cancelPump()
		cancelDial()
		closeMasqueTransport(udpConn, qtr, qconn, tr, conn)
	}
	t.mu.Unlock()
	// A completed CONNECT-IP exchange is the healthy signal this layer has.
	noteMasqueHealthy()
	return true
}

// masqueQUICConfig builds the QUIC transport configuration used for both direct
// and nested MASQUE tunnels with sized flow-control windows so high-BDP paths
// are not throttled by quic-go's 512KB defaults during probes or bursts.
func masqueQUICConfig(timeout time.Duration) *quic.Config {
	return &quic.Config{
		EnableDatagrams:                true,
		KeepAlivePeriod:                masqueKeepalive,
		HandshakeIdleTimeout:           timeout,
		InitialStreamReceiveWindow:     2 << 20,
		MaxStreamReceiveWindow:         16 << 20,
		InitialConnectionReceiveWindow: 4 << 20,
		MaxConnectionReceiveWindow:     32 << 20,
		// Adaptive: grows after a session dies mid-flight, back to base once
		// a tunnel has proved it can carry traffic.
		MaxIdleTimeout: masqueIdleTimeout(),
	}
}

func connectNestedMasque(ctx context.Context, n *nest, tlsCfg *tls.Config, qcfg *quic.Config, remote *net.UDPAddr) (io.Closer, *quic.Transport, *quic.Conn, *http3.Transport, *connectip.Conn, error) {
	if remote == nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("missing UDP endpoint")
	}
	pc, err := n.net.ListenUDPAddrPort(netip.AddrPortFrom(n.local, 0))
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	qtr := &quic.Transport{Conn: pc, ConnectionIDLength: 20}
	qconn, err := qtr.Dial(ctx, remote, tlsCfg, qcfg)
	if err != nil {
		_ = qtr.Close()
		_ = pc.Close()
		return nil, nil, nil, nil, nil, err
	}
	tr := &http3.Transport{
		EnableDatagrams: true,
		AdditionalSettings: map[uint64]uint64{
			0x276: 1,
		},
		DisableCompression: true,
	}
	hconn := tr.NewClientConn(qconn)
	tmpl := uritemplate.MustNew(masqueConnectURI)
	headers := http.Header{"User-Agent": []string{""}}
	ipConn, _, err := connectip.Dial(ctx, hconn, tmpl, "cf-connect-ip", headers, true)
	if err != nil {
		_ = tr.Close()
		_ = qconn.CloseWithError(0, "connect-ip dial failed")
		_ = qtr.Close()
		_ = pc.Close()
		return nil, nil, nil, nil, nil, err
	}
	return pc, qtr, qconn, tr, ipConn, nil
}

func closeMasqueTransport(udpConn io.Closer, qtr *quic.Transport, qconn *quic.Conn, tr *http3.Transport, conn *connectip.Conn) {
	if conn != nil {
		conn.Close()
	}
	if tr != nil {
		tr.Close()
	}
	if qconn != nil {
		_ = qconn.CloseWithError(0, "closed")
	}
	if qtr != nil {
		_ = qtr.Close()
	}
	if udpConn != nil {
		_ = udpConn.Close()
	}
}
