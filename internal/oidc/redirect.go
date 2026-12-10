package oidc

import (
	"errors"
	"net/url"
	"strings"
)

// maxRedirectURI bounds a registered address.
const maxRedirectURI = 2048

// CheckRedirectURI reports whether raw may be registered as one of a
// client's addresses: a redirect URI, a post-logout redirect URI or its
// after-sign-up address. It must be absolute and https, with a host and
// with no fragment, user info or "*". Plain http is allowed only when dev
// is set (a dev client) and the host is exactly localhost or 127.0.0.1.
// The address is stored and later matched byte for byte, so nothing here
// normalises it, and no pattern or wildcard is ever allowed.
func CheckRedirectURI(raw string, dev bool) error {
	if raw == "" || len(raw) > maxRedirectURI {
		return errors.New("Redirect addresses must be full https addresses of at most 2048 characters, such as https://app.example.com/callback")
	}
	if strings.Contains(raw, "*") {
		return errors.New("Redirect addresses may not hold a *: write each address out in full")
	}
	if strings.Contains(raw, "#") {
		return errors.New("Redirect addresses may not have a # part")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" || u.Hostname() == "" {
		return errors.New("Redirect addresses must be full addresses, such as https://app.example.com/callback")
	}
	if u.User != nil {
		return errors.New("Redirect addresses may not hold a user name or password")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if dev && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1") && u.Host != "" {
			return nil
		}
	}
	return errors.New("Redirect addresses must be https. Plain http is allowed only for localhost or 127.0.0.1, on a --dev client")
}
