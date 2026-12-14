package console

import (
	"context"
	"errors"
	"net/http"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The Upgrade server button. A server the console ordered is kept on the
// console's pinned release by the upgrade sweep (upgrade.go). A workspace
// a team added by hand is never upgraded on its own: a team admin sees,
// on its settings page, the release it runs and, when the gateway can
// take an upgrade request (upgradeSince or later) and is below the pin,
// an Upgrade server button that sends it one upgrade request to the pin.
// A gateway too old for that, or a local build, gets the steps to run on
// the server instead.

// upgradeButtonBy is who the button's upgrade requests are from, as the
// gateway's request list shows them. It differs from upgradeRequestedBy,
// so the sweep's back-off (upgradeRequests) never counts a request a
// person sent, and the gateway's list tells the two apart. Who pressed
// the button is in the console's audit log.
const upgradeButtonBy = "console:upgrade-button"

// manualUpgrade is how a server the console cannot upgrade is upgraded by
// hand.
const manualUpgrade = "install the new release on the server and run sudo hatchyard upgrade there"

// serverUpgrade is the settings page's Hatchyard version part, for a team
// admin on a workspace added by hand.
type serverUpgrade struct {
	// From is the release the gateway runs ("" when it does not say);
	// To is the console's pin.
	From, To string
	// Open is the release of an upgrade waiting or running, or "".
	Open string
	// CanUpgrade offers the button.
	CanUpgrade bool
	// Manual, when set, says how to upgrade it by hand instead.
	Manual string
}

// serverUpgradeFor reads in's gateway for the settings page: nil when the
// console pins no release, the gateway does not answer, or there is
// nothing to say (it runs the pin or later, or is held).
func (s *Server) serverUpgradeFor(ctx context.Context, in *Install) *serverUpgrade {
	pin := s.upgradePin()
	if pin == "" {
		return nil
	}
	c, ok := s.installClient(in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	info, err := c.Install(ctx)
	if err != nil {
		return nil
	}
	u := &serverUpgrade{From: info.Version, To: pin}
	if !versionAtLeast(info.Version, upgradeSince) {
		u.Manual = manualUpgradeText(info.Version)
		return u
	}
	if reqs, err := c.ListInstalls(ctx, upgradeRequestLimit); err == nil {
		if q := openUpgrade(reqs); q != nil {
			u.Open = q.Version
			if u.Open == "" {
				u.Open = pin
			}
			return u
		}
	}
	if versionAtLeast(info.Version, pin) || info.Hold != "" {
		return nil
	}
	u.CanUpgrade = true
	return u
}

// manualUpgradeText says that a gateway on version cannot be upgraded
// from the console, and how to upgrade it.
func manualUpgradeText(version string) string {
	switch {
	case version == "":
		return "This server runs a Hatchyard release older than " + upgradeSince + ", which the console cannot upgrade. To upgrade it, " + manualUpgrade + "."
	case !releaseVersion.MatchString(version):
		return "This server runs a local build of Hatchyard, which the console cannot upgrade. To upgrade it, " + manualUpgrade + "."
	}
	return "This server runs Hatchyard " + version + ". The console can upgrade servers from " + upgradeSince + " on; to upgrade this one, " + manualUpgrade + "."
}

// openUpgrade is an upgrade request among reqs that is waiting or
// running, whoever sent it, or nil.
func openUpgrade(reqs []gateway.InstallRequest) *gateway.InstallRequest {
	for i := range reqs {
		if q := &reqs[i]; q.Kind == "upgrade" && (q.State == "pending" || q.State == "running") {
			return q
		}
	}
	return nil
}

// installUpgrade is POST /installs/{id}/upgrade: a team admin asks a
// workspace added by hand to upgrade Hatchyard to the console's pin.
func (s *Server) installUpgrade(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	accountID := stateOf(r).account.ID
	again := func(status int, msg string) {
		s.renderSettings(w, r, status, in, msg, "", in.Name, nil)
	}
	ordered, err := s.store.InstallOrdered(in.TeamID, in.ID)
	if err != nil {
		panic(err)
	}
	if ordered {
		again(http.StatusConflict, "Hatchyard runs this server and keeps it up to date itself. Nothing was changed.")
		return
	}
	pin := s.upgradePin()
	if pin == "" {
		again(http.StatusConflict, "This console is not a release build, so it has no Hatchyard release to upgrade servers to. Nothing was changed.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusBadGateway, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	info, err := c.Install(ctx)
	if err != nil {
		again(http.StatusBadGateway, upgradeReachProblem(s.problemText(r, in, err), in.URL)+" Nothing was changed.")
		return
	}
	switch {
	case versionAtLeast(info.Version, pin):
		s.renderInstallEditNotice(w, r, in, "This server already runs Hatchyard "+info.Version+". Nothing was changed.")
		return
	case !versionAtLeast(info.Version, upgradeSince):
		again(http.StatusConflict, manualUpgradeText(info.Version)+" Nothing was changed.")
		return
	}
	// The server's own upgrade: the console's request (operator); the
	// admin who asked is audited.
	_, err = c.QueueUpgrade(s.asConsoleAt(ctx, *in, info.Version), pin, upgradeButtonBy)
	switch {
	case err == nil:
	case errors.Is(err, client.ErrConflict):
		again(http.StatusConflict, "An upgrade of Hatchyard on this server is already waiting or running. Wait until it has finished; this page shows when it is.")
		return
	case client.StatusCode(err) == 0 || gatewayProblem(err) == problemKey:
		again(http.StatusBadGateway, upgradeReachProblem(s.problemText(r, in, err), in.URL)+" Nothing was changed.")
		return
	default:
		s.log.WarnContext(r.Context(), "a workspace refused an upgrade request", "install_id", in.ID, "version", pin, "running", info.Version, "err", err)
		again(http.StatusBadGateway, "The server did not take the upgrade to "+pin+". Nothing was changed. If it keeps refusing, upgrade it by hand: "+manualUpgrade+".")
		return
	}
	s.audit(accountID, "server_upgrade_requested", "install "+in.ID+": "+info.Version+" to "+pin)
	s.renderInstallEditNotice(w, r, in, "Upgrade to "+pin+" started. The server restarts Hatchyard to upgrade, which takes a few minutes; its apps and data are kept. If the upgrade fails, the server puts the old version back by itself.")
}

// savedAddress is ", <address>" for a message about a workspace's saved
// gateway address, or "" when the address is made from the server's IP:
// people are never shown a server's IP.
func savedAddress(address string) string {
	if address == "" || ipBasedHost(address) {
		return ""
	}
	return ", " + address
}

// upgradeReachProblem is why the console could not ask in's server to
// upgrade: a refused key keeps its own words; anything else is said as
// the saved address not answering.
func upgradeReachProblem(problem, address string) string {
	if problem == keyRefused {
		return problem
	}
	return "The console could not reach this workspace's gateway at its saved address" + savedAddress(address) + ". Check that the server is running and try again in a minute."
}
