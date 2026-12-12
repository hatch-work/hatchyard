package console

// The front door's sign-in client (design: front door for private apps).
// Every gateway that trusts this console as its issuer (mcp_gateways.go)
// also gets a door client: a confidential sign-in client with id gw-<n>,
// n its mcp_gateways id, which the gateway uses to sign people in to the
// team's private apps. It is made here, never with `client add`, and:
//
//   - It is sent to the gateway (PUT /api/admin/door-client) by the same
//     code and on the same schedule as the trusted issuer: right after a
//     hosted server registers, by the issuer sweep every 10 minutes, and,
//     for a server added by hand, once a team admin turns sign-in on.
//     Turning sign-in off turns the client off, which ends every sign-in
//     it holds, and clears it on the gateway.
//   - Its secret is new whenever the server's operator key is: the old
//     secret works for 24 more hours, so the gateway never stops.
//   - Its redirect addresses come only from PUT /api/door/hosts
//     (door_api.go), each host checked against the team's own names.
//   - It may ask for openid, email and hatchyard:team only, with a code
//     and PKCE or a refresh token, and signs in only members of its own
//     team, with no consent screen (first party).

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// doorClientPrefix starts every door client's id.
const doorClientPrefix = "gw-"

// doorClientRE is a door client's id.
var doorClientRE = regexp.MustCompile(`^gw-[1-9][0-9]{0,18}$`)

// doorScopes are the only scopes a door client may ask for.
var doorScopes = []string{"openid", "email", "hatchyard:team"}

// doorClientName is the name a door client is stored with.
const doorClientName = "Your team's private apps"

// doorClientID is the door client of gateway row gatewayID.
func doorClientID(gatewayID int64) string {
	return doorClientPrefix + strconv.FormatInt(gatewayID, 10)
}

// isDoorClientID says whether id is a door client's.
func isDoorClientID(id string) bool { return doorClientRE.MatchString(id) }

// doorScopeOK says whether every scope in scope is one a door client may
// have.
func doorScopeOK(scope string) bool {
	for _, s := range strings.Fields(scope) {
		if !slices.Contains(doorScopes, s) {
			return false
		}
	}
	return true
}

// doorSealAD binds a door client's sealed secret to its id.
func doorSealAD(clientID string) string { return "door-client:" + clientID }

// doorSecret is gateway g's door client secret for install in: made, or
// made again when the server's operator key changed (the old one keeps
// working for 24 hours), and turned on. It also reports the row.
func (s *Server) doorSecret(in *Install, g mcpGateway) (string, doorClientRow, error) {
	clientID := doorClientID(g.ID)
	fp, ok := s.keyFingerprint(in)
	if !ok {
		return "", doorClientRow{}, errKeyUnopened
	}
	d, err := s.store.doorClientOf(g.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", doorClientRow{}, err
	}
	if err == nil && d.KeyHash == fp {
		if plain, err := s.sealer.Open(doorSealAD(clientID), d.SealedSecret); err == nil {
			if err := s.store.enableDoorClient(clientID); err != nil {
				return "", doorClientRow{}, err
			}
			return string(plain), d, nil
		}
		// A secret that no longer opens is replaced, like a new key.
	}
	secret, err := randomToken()
	if err != nil {
		return "", doorClientRow{}, err
	}
	sealed, err := s.sealer.Seal(doorSealAD(clientID), []byte(secret))
	if err != nil {
		return "", doorClientRow{}, err
	}
	if err := s.store.putDoorClient(g.ID, clientID, doorClientName, newDoorSecret{Hash: hashToken(secret), KeyHash: fp, Sealed: sealed}, s.now()); err != nil {
		return "", doorClientRow{}, err
	}
	if d.ClientID != "" {
		s.audit(in.AccountID, "door_client_rotated", "install "+in.ID)
	}
	d, err = s.store.doorClientOf(g.ID)
	return secret, d, err
}

// pushDoor sends in's gateway its door client when the gateway does not
// already hold this one. The caller holds issuerMu and has just put the
// trusted issuer policy in place for g. A gateway older than the door (404)
// or one that cannot have it (409: no master key, or a server without a
// domain) is left without one, and its apps cannot be made private.
func (s *Server) pushDoor(ctx context.Context, in Install, g mcpGateway) error {
	secret, d, err := s.doorSecret(&in, g)
	if err != nil {
		return err
	}
	c, ok := s.installClient(&in)
	if !ok {
		return errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	want := gateway.DoorClientInput{ClientID: d.ClientID, ClientSecret: secret, Issuer: s.publicURL,
		TeamID: strconv.FormatInt(in.TeamID, 10), InstallID: g.ID}
	have, err := c.DoorClient(ctx)
	if err != nil {
		if doorNotOffered(err) {
			return nil
		}
		return err
	}
	hash := hashToken(secret)
	if have.Set && have.ClientID == want.ClientID && have.Issuer == want.Issuer && have.TeamID == want.TeamID &&
		have.InstallID == want.InstallID && d.PushedHash == hash {
		return nil
	}
	if _, err := c.SetDoorClient(ctx, want); err != nil {
		if doorNotOffered(err) {
			s.log.InfoContext(ctx, "a server cannot take the front door's sign-in client, so its apps stay open to anyone", "install", in.ID,
				"status", client.StatusCode(err))
			return nil
		}
		return err
	}
	if err := s.store.markDoorPushed(g.ID, hash, s.now()); err != nil {
		return err
	}
	s.audit(in.AccountID, "door_client_set", "install "+in.ID)
	return nil
}

// doorNotOffered says whether a gateway answered the door client's route
// as one that has no door (404, 405) or cannot have one (409).
func doorNotOffered(err error) bool {
	switch client.StatusCode(err) {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusConflict:
		return true
	}
	return false
}

// pushDoorAfterIssuer is pushDoor right after the issuer policy was put in
// place. A failure is only logged: the issuer sweep tries again.
func (s *Server) pushDoorAfterIssuer(ctx context.Context, in Install, g mcpGateway) {
	if err := s.pushDoor(ctx, in, g); err != nil {
		s.log.WarnContext(ctx, "a server could not be sent the front door's sign-in client yet; the issuer sweep tries again", "install", in.ID, "err", err)
	}
}

// endDoor turns the door client of in off, ending every sign-in it holds,
// and clears it on the gateway when the gateway holds this console's
// client for in. The gateway's part is best effort: without the client it
// refuses every visitor to a private app, and with a client the console
// turned off no sign-in or refresh works either.
func (s *Server) endDoor(ctx context.Context, in *Install) error {
	clientID, err := s.store.endDoorClient(in.ID, s.now())
	if err != nil || clientID == "" {
		return err
	}
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	have, err := c.DoorClient(ctx)
	if err != nil {
		if doorNotOffered(err) {
			return nil
		}
		return err
	}
	if !have.Set || have.ClientID != clientID || have.Issuer != s.publicURL {
		return nil
	}
	if err := c.ClearDoorClient(ctx); err != nil && !doorNotOffered(err) {
		return err
	}
	return nil
}

// doorTeamAllowed says whether a person in team teamID may sign in with
// door client clientID: only members of the client's own team may, so no
// other team's gateway ever learns who they are. A store error refuses.
func (s *Server) doorTeamAllowed(ctx context.Context, clientID string, teamID int64) bool {
	team, err := s.store.doorClientTeam(clientID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "the front door's team could not be read", "err", err)
		}
		return false
	}
	return teamID != 0 && team == teamID
}
