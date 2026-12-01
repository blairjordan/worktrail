package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type clientMetadata struct {
	ID            string   `json:"client_id,omitempty"`
	Name          string   `json:"client_name,omitempty"`
	Source        string   `json:"client_uri,omitempty"`
	Redirects     []string `json:"redirect_uris"`
	Grants        []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
	AuthMethod    string   `json:"token_endpoint_auth_method"`
	Application   string   `json:"application_type,omitempty"`
}

func (c clientMetadata) grants(grant string) bool {
	return slices.Contains(c.Grants, grant)
}

func (c clientMetadata) display() string {
	if c.Name != "" {
		return c.Name
	}
	return c.ID
}

func validateClient(c *clientMetadata) string {
	c.Name = strings.TrimSpace(c.Name)
	if len(c.Name) > 128 || len(c.Redirects) > 10 || len(c.Source) > 2048 ||
		(c.AuthMethod != "" && c.AuthMethod != "none") ||
		(c.Application != "" && c.Application != "web" && c.Application != "native") {
		return "invalid_client_metadata"
	}
	c.AuthMethod = "none"
	if c.Source != "" {
		u, err := url.Parse(c.Source)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
			return "invalid_client_metadata"
		}
	}
	if len(c.Grants) == 0 {
		c.Grants = []string{"authorization_code"}
	}
	for _, grant := range c.Grants {
		if grant != "authorization_code" && grant != "refresh_token" && grant != deviceGrant {
			return "invalid_client_metadata"
		}
	}
	if !c.grants("authorization_code") && !c.grants(deviceGrant) {
		return "invalid_client_metadata"
	}
	if c.grants("authorization_code") {
		if len(c.Redirects) == 0 {
			return "invalid_redirect_uri"
		}
		if len(c.ResponseTypes) == 0 {
			c.ResponseTypes = []string{"code"}
		}
	}
	for _, response := range c.ResponseTypes {
		if response != "code" || !c.grants("authorization_code") {
			return "invalid_client_metadata"
		}
	}
	for _, raw := range c.Redirects {
		if !validRedirect(raw, c.Application == "native") {
			return "invalid_redirect_uri"
		}
	}
	return ""
}

var redirectHost = regexp.MustCompile(`^[a-zA-Z0-9.:[\]-]+$`)

func validRedirect(raw string, native bool) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Hostname() == "" || u.User != nil ||
		u.Fragment != "" || u.Opaque != "" || strings.HasSuffix(u.Host, ":") || !redirectHost.MatchString(u.Host) || strings.ContainsAny(raw, "\\#\r\n\t") {
		return false
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return false
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return false
		}
	}
	if u.Scheme == "http" {
		return localHost(u.Hostname())
	}
	return u.Scheme == "https" && (!native || localHost(u.Hostname()))
}

func (c clientMetadata) matchesRedirect(raw string) bool {
	if slices.Contains(c.Redirects, raw) {
		return true
	}
	if !c.native() {
		return false
	}
	candidate := nativeLoopbackKey(raw)
	if candidate == "" {
		return false
	}
	for _, registered := range c.Redirects {
		if nativeLoopbackKey(registered) == candidate {
			return true
		}
	}
	return false
}

// native reports whether the client may choose its loopback port. Clients that
// declare no type and list only portless HTTP loopback callbacks can only run on
// the user's device and leave the port open; client ID metadata documents such
// as Claude Code's look like this. A client that names a port keeps it.
func (c clientMetadata) native() bool {
	if c.Application != "" {
		return c.Application == "native"
	}
	if len(c.Redirects) == 0 {
		return false
	}
	for _, registered := range c.Redirects {
		u, err := url.Parse(registered)
		if err != nil || u.Port() != "" || nativeLoopbackKey(registered) == "" {
			return false
		}
	}
	return true
}

// A native app may select its loopback port when it launches (RFC 8252 7.3).
// Ignore only the port and retain the registered URI's literal scheme, host,
// path and query, so localhost never stands in for 127.0.0.1 or the reverse.
func nativeLoopbackKey(raw string) string {
	if !validRedirect(raw, true) {
		return ""
	}
	u, _ := url.Parse(raw)
	if u.Scheme != "http" {
		return ""
	}
	if u.Hostname() != "localhost" {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Unmap().IsLoopback() {
			return ""
		}
	}
	scheme, rest, _ := strings.Cut(raw, "://")
	host := u.Host
	if port := u.Port(); port != "" {
		host = strings.TrimSuffix(host, ":"+port)
	}
	return scheme + "://" + host + strings.TrimPrefix(rest, u.Host)
}

func (s *Server) registerClient(w http.ResponseWriter, r *http.Request) {
	if !s.allow("register:"+remoteIP(r.RemoteAddr), 40, time.Minute) {
		oauthError(w, "temporarily_unavailable")
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		oauthError(w, "invalid_client_metadata")
		return
	}
	var c clientMetadata
	if !decodeOne(http.MaxBytesReader(w, r.Body, 16<<10), &c) {
		oauthError(w, "invalid_client_metadata")
		return
	}
	if code := validateClient(&c); code != "" {
		oauthError(w, code)
		return
	}
	id, err := randomValue("client_")
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	c.ID = id
	redirects, _ := json.Marshal(c.Redirects)
	grants, _ := json.Marshal(c.Grants)
	if _, err = s.db.ExecContext(r.Context(), s.sql(`INSERT INTO qw_oauth_clients (id,name,source,redirects,grants,application)
		VALUES (?,?,?,?,?,?)`), c.ID, c.Name, c.Source, string(redirects), string(grants), c.Application); err != nil {
		oauthError(w, "server_error")
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func decodeOne(reader io.Reader, destination any) bool {
	d := json.NewDecoder(reader)
	if err := d.Decode(destination); err != nil {
		return false
	}
	var extra any
	return errors.Is(d.Decode(&extra), io.EOF)
}

func (s *Server) client(ctx context.Context, id, ip string, resolve bool) (clientMetadata, error) {
	var c clientMetadata
	if id == cliClient {
		return clientMetadata{ID: id, Name: "Worktrail CLI", Grants: []string{deviceGrant, "refresh_token"}}, nil
	}
	var redirects, grants string
	err := s.db.QueryRowContext(ctx, s.sql(`SELECT name, source, redirects, grants, application FROM qw_oauth_clients WHERE id=?`), id).
		Scan(&c.Name, &c.Source, &redirects, &grants, &c.Application)
	if err == nil {
		c.ID = id
		c.AuthMethod = "none"
		if json.Unmarshal([]byte(redirects), &c.Redirects) != nil || json.Unmarshal([]byte(grants), &c.Grants) != nil {
			return c, errors.New("invalid stored OAuth client")
		}
		return c, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	if !resolve || !s.allow("resolve:"+ip, 12, time.Minute) {
		return c, sql.ErrNoRows
	}
	return fetchClientDocument(ctx, id)
}

func fetchClientDocument(ctx context.Context, id string) (clientMetadata, error) {
	var c clientMetadata
	u, err := url.Parse(id)
	if err != nil || len(id) > 2048 || u.Scheme != "https" || u.Hostname() == "" ||
		u.User != nil || u.Opaque != "" || (u.Port() != "" && u.Port() != "443") ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(id, "#") || u.Path == "" || u.Path == "/" ||
		!strings.Contains(u.Hostname(), ".") || net.ParseIP(u.Hostname()) != nil {
		return c, sql.ErrNoRows
	}
	transport := &http.Transport{
		DialContext:           dialPublic,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	hc := &http.Client{Timeout: 6 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return c, sql.ErrNoRows
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return c, sql.ErrNoRows
	}
	defer resp.Body.Close()
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || media != "application/json" {
		return c, sql.ErrNoRows
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (16<<10)+1))
	if err != nil || len(raw) > 16<<10 || json.Unmarshal(raw, &c) != nil || c.ID != id || validateClient(&c) != "" {
		return c, sql.ErrNoRows
	}
	return c, nil
}

var deniedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}
var publicIPv6 = netip.MustParsePrefix("2000::/3")

func publicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || (addr.Is6() && !publicIPv6.Contains(addr)) {
		return false
	}
	for _, network := range deniedNetworks {
		if network.Contains(addr) {
			return false
		}
	}
	return true
}

func dialPublic(ctx context.Context, network, endpoint string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || port != "443" {
		return nil, errors.New("invalid client document endpoint")
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("client document has no address")
	}
	// Check all DNS answers and dial only the checked address. TLS still validates
	// the certificate against the URL's original hostname.
	for _, addr := range addresses {
		if !publicIP(addr) {
			return nil, errors.New("client document must use a public address")
		}
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	for _, addr := range addresses {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		err = dialErr
	}
	return nil, err
}
