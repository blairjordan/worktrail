package auth

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// PublicOrigin normalizes the configured origin shared by OAuth, passkeys and
// the HTTP Host guard. Scheme, hostname, and effective port follow browser rules.
func PublicOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || !cleanURL(u, raw) || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return nil, errors.New("public URL must be an absolute origin")
	}
	host, ok := canonicalAuthority(u)
	if !ok {
		return nil, errors.New("public URL has an invalid hostname or port")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && localHost(u.Hostname())) {
		return nil, errors.New("public URL requires HTTPS or local HTTP")
	}
	return &url.URL{Scheme: u.Scheme, Host: host}, nil
}

func cleanURL(u *url.URL, raw string) bool {
	return u.Hostname() != "" && u.User == nil && u.Opaque == "" &&
		u.RawQuery == "" && !u.ForceQuery && !strings.Contains(raw, "#")
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func canonicalAuthority(u *url.URL) (string, bool) {
	hostname := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(hostname); ip == nil {
		if strings.HasPrefix(u.Host, "[") || len(hostname) > 253 {
			return "", false
		}
		for _, label := range strings.Split(hostname, ".") {
			if !dnsLabel.MatchString(label) {
				return "", false
			}
		}
	}
	port := u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
		port = strconv.FormatUint(n, 10)
		if port == defaultPort(u.Scheme) {
			port = ""
		}
	}
	if port != "" {
		return net.JoinHostPort(hostname, port), true
	}
	if strings.Contains(hostname, ":") {
		return "[" + hostname + "]", true
	}
	return hostname, true
}

func defaultPort(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}

// MatchesHost accepts the configured public authority, including its explicit
// default port. The origin stays fixed even if a proxy supplies other headers.
func MatchesHost(origin *url.URL, host string) bool {
	if !redirectHost.MatchString(host) {
		return false
	}
	if strings.EqualFold(origin.Host, host) {
		return true
	}
	u, err := url.Parse(origin.Scheme + "://" + host)
	if err != nil {
		return false
	}
	canonical, ok := canonicalAuthority(u)
	return ok && canonical == origin.Host
}

func (s *Server) matchesResource(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !cleanURL(u, raw) || u.EscapedPath() != "/mcp" {
		return false
	}
	host, ok := canonicalAuthority(u)
	return ok && u.Scheme+"://"+host == s.issuer
}
