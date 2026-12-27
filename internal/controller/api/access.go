package api

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const (
	cfAccessJWTHeader = "Cf-Access-Jwt-Assertion"

	accessJWKSCacheTTL       = 5 * time.Minute
	accessJWKSRefreshCool    = 10 * time.Second
	accessDefaultClockSkew   = 30 * time.Second
	accessMaxJWKSBodyBytes   = 1 << 20
	accessMinRSAModulusBits  = 2048
	accessDefaultTunnelHost  = "rpc.example.com"
	accessPrincipalNameLimit = 128
)

var cfTunnelSignalHeaders = []string{
	"Cf-Connecting-Ip",
	"Cf-Ray",
	"Cf-Visitor",
	"Cf-Access-Client-Id",
	"Cf-Access-Client-Secret",
	"Cf-Access-Authenticated-User-Email",
}

// AccessConfig configures origin-side Cloudflare Access JWT verification.
type AccessConfig struct {
	AUD               []string
	TeamDomain        string
	JWKSURL           string
	Issuer            string
	TunnelHosts       []string
	TunnelNodes       []string
	StrictTunnelNodes bool
	AllowLoopback     bool
	ClockSkew         time.Duration
	HTTPClient        *http.Client
	Now               func() time.Time
	StaticKeys        map[string]crypto.PublicKey
}

// AccessPrincipal is the authenticated Cloudflare Access identity on a request.
type AccessPrincipal struct {
	Subject       string
	Email         string
	CommonName    string
	PrincipalName string
}

// Node returns the synthetic service-tagged Node representing this Access caller.
func (p AccessPrincipal) Node() Node {
	return Node{
		Name: p.PrincipalName,
		Tags: []string{"tag:" + model.TagSvc},
	}
}

type accessCtxKey struct{}

// AccessFrom returns the verified Cloudflare Access principal when a request
// authenticated through Cloudflare Access.
func AccessFrom(ctx context.Context) (AccessPrincipal, bool) {
	p, ok := ctx.Value(accessCtxKey{}).(AccessPrincipal)
	return p, ok
}

type accessAuthError struct {
	status int
	msg    string
}

func (e *accessAuthError) Error() string { return e.msg }

// AccessVerifier verifies Cloudflare Access JWT assertions against JWKS/static
// keys and enforces audience, issuer, and lifetime claims.
type AccessVerifier struct {
	auds              []string
	issuer            string
	jwksURL           string
	tunnelHosts       map[string]bool
	tunnelNodes       map[string]bool
	strictTunnelNodes bool
	allowLoopback     bool
	clockSkew         time.Duration
	hc                *http.Client
	now               func() time.Time
	staticKeys        map[string]crypto.PublicKey

	mu          sync.RWMutex
	keys        map[string]crypto.PublicKey
	fetchedAt   time.Time
	lastAttempt time.Time
	refreshMu   sync.Mutex
}

// ParseAccessConfig builds an AccessConfig from controller CLI flags / env vars.
// It returns (nil, nil) when all three core inputs (aud, teamDomain, jwksURL) are
// empty so unconfigured controllers keep direct tailnet-only auth.
func ParseAccessConfig(audCSV, teamDomain, jwksURL, tunnelNodesCSV, tunnelHostsCSV string, strictTunnelNodes bool) (*AccessConfig, error) {
	audCSV = strings.TrimSpace(audCSV)
	teamDomain = strings.TrimSpace(teamDomain)
	jwksURL = strings.TrimSpace(jwksURL)
	if audCSV == "" && teamDomain == "" && jwksURL == "" {
		return nil, nil
	}
	auds := splitTrimmedCSV(audCSV)
	if len(auds) == 0 {
		return nil, errors.New("cf-access: AUD is required when Cloudflare Access verification is enabled")
	}
	if teamDomain == "" && jwksURL == "" {
		return nil, errors.New("cf-access: team-domain or jwks-url is required when Cloudflare Access verification is enabled")
	}
	if jwksURL != "" {
		u, err := url.Parse(jwksURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("cf-access: bad jwks-url %q", jwksURL)
		}
	}
	hosts := splitTrimmedCSV(tunnelHostsCSV)
	if len(hosts) == 0 {
		hosts = []string{accessDefaultTunnelHost}
	}
	return &AccessConfig{
		AUD:               auds,
		TeamDomain:        teamDomain,
		JWKSURL:           jwksURL,
		TunnelHosts:       hosts,
		TunnelNodes:       splitTrimmedCSV(tunnelNodesCSV),
		StrictTunnelNodes: strictTunnelNodes,
		AllowLoopback:     true,
	}, nil
}

// NewAccessVerifier constructs a fail-closed AccessVerifier.
func NewAccessVerifier(cfg AccessConfig) (*AccessVerifier, error) {
	var auds []string
	for _, a := range cfg.AUD {
		if a = strings.TrimSpace(a); a != "" {
			auds = append(auds, a)
		}
	}
	if len(auds) == 0 {
		return nil, errors.New("cf-access: at least one AUD is required")
	}

	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if td := strings.TrimSpace(cfg.TeamDomain); td != "" {
		norm, err := normalizeTeamDomain(td)
		if err != nil {
			return nil, err
		}
		if issuer == "" {
			issuer = norm
		}
		if jwksURL == "" {
			jwksURL = norm + "/cdn-cgi/access/certs"
		}
	}
	if jwksURL == "" && len(cfg.StaticKeys) == 0 {
		return nil, errors.New("cf-access: JWKSURL, TeamDomain, or StaticKeys is required")
	}
	if jwksURL != "" {
		u, err := url.Parse(jwksURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("cf-access: invalid JWKSURL %q", jwksURL)
		}
	}

	hosts := map[string]bool{}
	for _, h := range cfg.TunnelHosts {
		if h = normalizeHost(h); h != "" {
			hosts[h] = true
		}
	}
	nodes := map[string]bool{}
	for _, n := range cfg.TunnelNodes {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			nodes[n] = true
		}
	}
	skew := cfg.ClockSkew
	if skew == 0 {
		skew = accessDefaultClockSkew
	} else if skew < 0 {
		skew = 0
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	static := make(map[string]crypto.PublicKey, len(cfg.StaticKeys))
	for k, v := range cfg.StaticKeys {
		if k != "" && v != nil {
			static[k] = v
		}
	}

	return &AccessVerifier{
		auds:              auds,
		issuer:            issuer,
		jwksURL:           jwksURL,
		tunnelHosts:       hosts,
		tunnelNodes:       nodes,
		strictTunnelNodes: cfg.StrictTunnelNodes,
		allowLoopback:     cfg.AllowLoopback,
		clockSkew:         skew,
		hc:                hc,
		now:               cfg.Now,
		staticKeys:        static,
		keys:              map[string]crypto.PublicKey{},
	}, nil
}

func normalizeTeamDomain(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("cf-access: invalid team domain %q", raw)
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

func normalizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(h, ".")
}

func splitTrimmedCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (v *AccessVerifier) currentNow(fallback time.Time) time.Time {
	if v.now != nil {
		return v.now()
	}
	if !fallback.IsZero() {
		return fallback
	}
	return time.Now().UTC()
}

func (v *AccessVerifier) hasTunnelSignal(r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get(cfAccessJWTHeader)) != "" {
		return true
	}
	for _, h := range cfTunnelSignalHeaders {
		if strings.TrimSpace(r.Header.Get(h)) != "" {
			return true
		}
	}
	if len(v.tunnelHosts) > 0 {
		if v.tunnelHosts[normalizeHost(r.Host)] {
			return true
		}
		if v.tunnelHosts[normalizeHost(r.Header.Get("X-Forwarded-Host"))] {
			return true
		}
	}
	return false
}

func (v *AccessVerifier) hasTunnelNodes() bool {
	return len(v.tunnelNodes) > 0
}

func (v *AccessVerifier) isTunnelNode(name string) bool {
	return v.tunnelNodes[strings.ToLower(strings.TrimSpace(name))]
}

// VerifyRequest verifies the Cf-Access-Jwt-Assertion header on r.
func (v *AccessVerifier) VerifyRequest(ctx context.Context, r *http.Request, now time.Time) (AccessPrincipal, error) {
	token := strings.TrimSpace(r.Header.Get(cfAccessJWTHeader))
	if token == "" {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "missing Cf-Access-Jwt-Assertion"}
	}
	return v.VerifyToken(ctx, token, v.currentNow(now))
}

// VerifyToken verifies a raw Cloudflare Access JWT string.
func (v *AccessVerifier) VerifyToken(ctx context.Context, token string, now time.Time) (AccessPrincipal, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt"}
	}
	if strings.Contains(token, "=") {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt"}
	}

	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt header"}
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt header"}
	}
	if hdr.Alg != "RS256" && hdr.Alg != "ES256" {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "unsupported cf-access jwt alg"}
	}
	if strings.TrimSpace(hdr.Kid) == "" {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "missing cf-access jwt kid"}
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt signature"}
	}

	pub, err := v.lookupKey(ctx, hdr.Kid, now)
	if err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "untrusted cf-access jwt key"}
	}
	if err := verifyJWSSignature(hdr.Alg, pub, parts[0]+"."+parts[1], sig); err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "invalid cf-access jwt signature"}
	}

	payRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt payload"}
	}
	var claims struct {
		AUD        audClaim `json:"aud"`
		Iss        string   `json:"iss"`
		Exp        *float64 `json:"exp"`
		Nbf        *float64 `json:"nbf"`
		Sub        string   `json:"sub"`
		Email      string   `json:"email"`
		CommonName string   `json:"common_name"`
	}
	if err := json.Unmarshal(payRaw, &claims); err != nil {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "malformed cf-access jwt payload"}
	}

	if claims.Exp == nil || *claims.Exp <= 0 {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "cf-access jwt missing exp"}
	}
	nowUnix := now.Unix()
	skewSec := int64(v.clockSkew.Seconds())
	if nowUnix > int64(*claims.Exp)+skewSec {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "cf-access jwt expired"}
	}
	if claims.Nbf != nil && nowUnix+skewSec < int64(*claims.Nbf) {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "cf-access jwt not yet valid"}
	}

	if v.issuer != "" {
		gotIss := strings.TrimRight(strings.TrimSpace(claims.Iss), "/")
		if gotIss != v.issuer {
			return AccessPrincipal{}, &accessAuthError{status: http.StatusForbidden, msg: "cf-access jwt issuer mismatch"}
		}
	}
	if !v.matchesAUD(claims.AUD) {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusForbidden, msg: "cf-access jwt audience mismatch"}
	}

	ident := firstNonEmptyStr(claims.CommonName, claims.Email, claims.Sub)
	if ident == "" {
		return AccessPrincipal{}, &accessAuthError{status: http.StatusUnauthorized, msg: "cf-access jwt missing identity"}
	}
	principal := "cf-access:" + strings.ToLower(ident)
	if len(principal) > accessPrincipalNameLimit {
		principal = principal[:accessPrincipalNameLimit]
	}
	return AccessPrincipal{
		Subject:       strings.TrimSpace(claims.Sub),
		Email:         strings.TrimSpace(claims.Email),
		CommonName:    strings.TrimSpace(claims.CommonName),
		PrincipalName: principal,
	}, nil
}

type audClaim []string

func (a *audClaim) UnmarshalJSON(b []byte) error {
	var single string
	if err := json.Unmarshal(b, &single); err == nil {
		if single != "" {
			*a = []string{single}
		}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(b, &multi); err == nil {
		*a = multi
		return nil
	}
	return errors.New("aud must be string or string array")
}

func (v *AccessVerifier) matchesAUD(got []string) bool {
	for _, g := range got {
		for _, want := range v.auds {
			if subtle.ConstantTimeCompare([]byte(g), []byte(want)) == 1 {
				return true
			}
		}
	}
	return false
}

func firstNonEmptyStr(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

func verifyJWSSignature(alg string, pub crypto.PublicKey, signingInput string, sig []byte) error {
	sum := sha256.Sum256([]byte(signingInput))
	switch alg {
	case "RS256":
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("key type mismatch")
		}
		return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, sum[:], sig)
	case "ES256":
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok || ecPub.Curve != elliptic.P256() {
			return errors.New("key type mismatch")
		}
		if len(sig) != 64 {
			return errors.New("bad ecdsa signature length")
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		if !ecdsa.Verify(ecPub, sum[:], r, s) {
			return errors.New("ecdsa verify failed")
		}
		return nil
	default:
		return errors.New("unsupported alg")
	}
}

func (v *AccessVerifier) lookupKey(ctx context.Context, kid string, now time.Time) (crypto.PublicKey, error) {
	if k, ok := v.staticKeys[kid]; ok {
		return k, nil
	}
	v.mu.RLock()
	k, ok := v.keys[kid]
	fresh := !v.fetchedAt.IsZero() && now.Sub(v.fetchedAt) < accessJWKSCacheTTL
	v.mu.RUnlock()
	if ok && fresh {
		return k, nil
	}
	if v.jwksURL == "" {
		return nil, errors.New("unknown kid")
	}

	v.refreshMu.Lock()
	defer v.refreshMu.Unlock()

	v.mu.RLock()
	k, ok = v.keys[kid]
	fresh = !v.fetchedAt.IsZero() && now.Sub(v.fetchedAt) < accessJWKSCacheTTL
	recentlyTried := !v.lastAttempt.IsZero() && now.Sub(v.lastAttempt) < accessJWKSRefreshCool
	v.mu.RUnlock()
	if ok && fresh {
		return k, nil
	}
	if recentlyTried {
		if ok {
			return k, nil
		}
		return nil, errors.New("unknown kid")
	}

	if err := v.refreshJWKS(ctx, now); err != nil {
		return nil, err
	}
	v.mu.RLock()
	k, ok = v.keys[kid]
	v.mu.RUnlock()
	if !ok {
		return nil, errors.New("unknown kid after refresh")
	}
	return k, nil
}

func (v *AccessVerifier) refreshJWKS(ctx context.Context, now time.Time) error {
	v.mu.Lock()
	v.lastAttempt = now
	v.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, accessMaxJWKSBodyBytes+1))
	if err != nil || len(raw) > accessMaxJWKSBodyBytes {
		return errors.New("jwks body unreadable or too large")
	}
	keys, err := parseJWKS(raw)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.keys = keys
	v.fetchedAt = now
	v.mu.Unlock()
	return nil
}

type jwkEntry struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func parseJWKS(raw []byte) (map[string]crypto.PublicKey, error) {
	var doc struct {
		Keys []jwkEntry `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	out := make(map[string]crypto.PublicKey, len(doc.Keys))
	for _, entry := range doc.Keys {
		if entry.Kid == "" {
			continue
		}
		if entry.Use != "" && entry.Use != "sig" {
			continue
		}
		pub, err := parseJWK(entry)
		if err != nil {
			continue
		}
		out[entry.Kid] = pub
	}
	if len(out) == 0 {
		return nil, errors.New("jwks contains no usable signing keys")
	}
	return out, nil
}

func parseJWK(j jwkEntry) (crypto.PublicKey, error) {
	switch j.Kty {
	case "RSA":
		if j.Alg != "" && j.Alg != "RS256" {
			return nil, errors.New("unsupported rsa alg")
		}
		nb, err := base64.RawURLEncoding.DecodeString(j.N)
		if err != nil || len(nb) == 0 {
			return nil, errors.New("bad rsa n")
		}
		eb, err := base64.RawURLEncoding.DecodeString(j.E)
		if err != nil || len(eb) == 0 || len(eb) > 8 {
			return nil, errors.New("bad rsa e")
		}
		n := new(big.Int).SetBytes(nb)
		if n.BitLen() < accessMinRSAModulusBits {
			return nil, errors.New("rsa modulus too small")
		}
		e := int(new(big.Int).SetBytes(eb).Int64())
		if e < 3 {
			return nil, errors.New("bad rsa exponent")
		}
		return &rsa.PublicKey{N: n, E: e}, nil
	case "EC":
		if j.Crv != "P-256" || (j.Alg != "" && j.Alg != "ES256") {
			return nil, errors.New("unsupported ec curve or alg")
		}
		xb, err := base64.RawURLEncoding.DecodeString(j.X)
		if err != nil || len(xb) == 0 || len(xb) > 32 {
			return nil, errors.New("bad ec x")
		}
		yb, err := base64.RawURLEncoding.DecodeString(j.Y)
		if err != nil || len(yb) == 0 || len(yb) > 32 {
			return nil, errors.New("bad ec y")
		}
		var xBytes, yBytes [32]byte
		copy(xBytes[32-len(xb):], xb)
		copy(yBytes[32-len(yb):], yb)
		uncompressed := make([]byte, 1+32+32)
		uncompressed[0] = 0x04
		copy(uncompressed[1:33], xBytes[:])
		copy(uncompressed[33:65], yBytes[:])
		if _, err := ecdh.P256().NewPublicKey(uncompressed); err != nil {
			return nil, err
		}
		return &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(xBytes[:]),
			Y:     new(big.Int).SetBytes(yBytes[:]),
		}, nil
	default:
		return nil, errors.New("unsupported kty")
	}
}

func isLoopbackAddr(remoteAddr string) bool {
	ip, err := netip.ParseAddr(hostOf(remoteAddr))
	return err == nil && ip.Unmap().IsLoopback()
}

func accessStatusOf(err error) int {
	var ae *accessAuthError
	if errors.As(err, &ae) {
		return ae.status
	}
	return http.StatusUnauthorized
}
