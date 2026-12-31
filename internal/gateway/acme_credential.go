package gateway

// The console's ACME credential, for wildcard certificates by DNS-01
// through the console (hatchyard upgrade --dns-provider console). The
// console alone holds the DNS token of the workspace zone; a server gets a
// credential for the console's ACME endpoint instead (console/acme.go),
// which writes only that server's own challenge records.
//
// POST /api/admin/acme-credential (operator key only) has the gateway ask
// the console for one with its door client, the only secret it shares with
// the console, and hands the answer to the caller: the installer, which
// keeps it in a kube-system Secret for Traefik. Each call makes a new
// credential and the console drops the earlier one at once, so the caller
// asks only when it has none that works. The password is never logged,
// audited or kept here.

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ACMECredential is the console's answer: lego's httpreq provider calls
// Endpoint/present and Endpoint/cleanup with HTTP Basic Username:Password.
type ACMECredential struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Endpoint string `json:"endpoint"`
	// Zone is the server's workspace address, the one domain the
	// console answers its certificate challenges for.
	Zone string `json:"zone"`
}

// acmeCredentialPath is the console's credential route, under its issuer.
const acmeCredentialPath = "/api/acme/credential"

// ACMEEndpoint is the ACME endpoint of the console at issuer: where its
// credentials are for.
func ACMEEndpoint(issuer string) string { return strings.TrimRight(issuer, "/") + "/api/acme" }

var (
	acmeUsernameRe = regexp.MustCompile(`^acme-[0-9a-f]{32}$`)
	acmePasswordRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// NotLinkedText is why a server with no door client cannot take the
// console's credential, and what to do.
const NotLinkedText = "This server is not linked to a console with sign-in on, so the console cannot answer its certificate challenges. Turn on sign-in for this server in the console's settings for it (a server the console ordered has it from the start), wait a few minutes, then run again. Or use your own DNS token: --dns-provider digitalocean --dns-token-file <file>."

// SameZone says whether the console's zone is domain.
func SameZone(zone, domain string) bool {
	zone, domain = strings.TrimSuffix(zone, "."), strings.TrimSuffix(domain, ".")
	return zone != "" && strings.EqualFold(zone, domain)
}

// ZoneMismatchText is why a server whose domain is not the console's
// zone for it cannot have its certificates through the console.
func ZoneMismatchText(zone, domain string) string {
	return fmt.Sprintf("the console answers certificate challenges only for this server's workspace address %s, but the server's domain is %s. Move the server to %s first (sudo hatchyard move --domain %s), or use your own DNS token: --dns-provider digitalocean --dns-token-file <file>", zone, domain, zone, zone)
}

// CheckACMECredential checks a credential the console sent for issuer,
// for a server whose domain is domain: the console must answer for that
// domain, or the server's certificate could never be issued.
func CheckACMECredential(c ACMECredential, issuer, domain string) error {
	switch {
	case !acmeUsernameRe.MatchString(c.Username):
		return refuse(http.StatusBadGateway, "the console's ACME username is not one it makes")
	case !acmePasswordRe.MatchString(c.Password):
		return refuse(http.StatusBadGateway, "the console's ACME password is not one it makes")
	case c.Endpoint != ACMEEndpoint(issuer):
		return refuse(http.StatusBadGateway, "the console's ACME endpoint is not under its own address %s", issuer)
	case c.Zone == "":
		return refuse(http.StatusBadGateway, "the console did not say which address its certificate credential is for, so it may be older than this server. Use your own DNS token instead: --dns-provider digitalocean --dns-token-file <file>")
	case !SameZone(c.Zone, domain):
		return refuse(http.StatusConflict, "%s", ZoneMismatchText(c.Zone, domain))
	}
	return nil
}

// ConsoleACMECredential asks the console for a new ACME credential with
// the door client.
func (g *Gateway) ConsoleACMECredential(ctx context.Context) (ACMECredential, error) {
	c := g.doorClientNow()
	if c == nil {
		return ACMECredential{}, refuse(http.StatusConflict, "%s", NotLinkedText)
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out ACMECredential
	var e struct {
		Error string `json:"error"`
	}
	status, err := g.doorConsoleCall(cctx, c, http.MethodPost, c.Issuer+acmeCredentialPath+"?install="+itoa64(c.InstallID), &out, &e)
	switch {
	case status == 0 && err != nil:
		return ACMECredential{}, refuse(http.StatusBadGateway, "%s; try again in a minute", err.Error())
	case status/100 != 2:
		msg := strings.TrimSpace(e.Error)
		if msg == "" || msg == "invalid_client" || len(msg) > 300 {
			msg = "it answered " + itoa64(int64(status))
		}
		return ACMECredential{}, refuse(http.StatusBadGateway, "the console refused the ACME credential: %s", msg)
	case err != nil:
		return ACMECredential{}, refuse(http.StatusBadGateway, "%s", err.Error())
	}
	if err := CheckACMECredential(out, c.Issuer, g.opts.Domain); err != nil {
		return ACMECredential{}, err
	}
	return out, nil
}

func (g *Gateway) apiPostACMECredential(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cred, err := g.ConsoleACMECredential(r.Context())
	g.auditChange(r, "console.acme_credential", "", err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cred)
}
