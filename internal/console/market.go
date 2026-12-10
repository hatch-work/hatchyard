package console

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// agentQuiet is how long a request may go without a sign of life before
	// the page says no agent has it.
	agentQuiet = 2 * time.Minute
	// maxRequestScan is how many recent requests the request page reads to
	// find the one it shows (the most the gateway returns).
	maxRequestScan = 100
	maxSetValue    = 1024
	maxRequestID   = 64
)

// toolRow is one catalog entry on the marketplace page.
type toolRow struct {
	Name      string
	Version   string
	Summary   string
	Requires  string
	Installed bool
	Revision  int
	SetKeys   []string
	// First says what installing it installs first, when it needs
	// building blocks the workspace lacks.
	First string
	// Title and URL are for the Open link of an installed tool.
	Title, URL string
	listingInfo
}

// linkableRequestID returns id when it is safe to put in a link, else "".
func linkableRequestID(id string) string {
	if id == "" || len(id) > maxRequestID {
		return ""
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return ""
		}
	}
	return id
}

// requestRowOf is a queued request as the pages draw it. A recipe request
// names its recipe where a bundle request names its bundle.
func requestRowOf(q gateway.InstallRequest) requestRow {
	target := q.Bundle
	if q.Kind == "recipe" {
		target = q.Recipe
	}
	return requestRow{ID: linkableRequestID(q.ID), Action: shorten(q.Action), Bundle: shorten(target), State: shorten(q.State),
		Progress: shorten(q.Progress), Message: shorten(plainRequestMessage(q.Message)), Created: day(q.CreatedAt), Updated: day(q.UpdatedAt)}
}

// installClient opens the install's sealed key and returns its gateway client.
func (s *Server) installClient(in *Install) (*client.Client, bool) {
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		return nil, false
	}
	return s.installGateway(in, string(key)), true
}

const keyUnreadable = "The stored operator key for this install could not be opened. Remove the install and add it again with its operator key."

// --- the marketplace ---

func (s *Server) marketPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.renderMarket(w, r, in, http.StatusOK, "")
}

// renderMarket draws the embedded catalog with what this install already has.
func (s *Server) renderMarket(w http.ResponseWriter, r *http.Request, in *Install, status int, errMsg string) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Marketplace", Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg,
		CanDeploy: s.canDeploy(r), TeamAdmin: s.canAdmin(r)}
	for _, t := range s.templates {
		p.Templates = append(p.Templates, s.cardOf(t, in.ID))
	}
	for _, rr := range s.recipeRows() {
		it, _ := s.marketItemOf(kindApp, rr.Name)
		p.Blocks = append(p.Blocks, s.cardOf(it, in.ID))
	}
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, status, "market", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	have := map[string]int{}
	bundles, err := c.ListBundles(ctx)
	if err != nil {
		p.Reach = s.reachNoteOf(r, in, err)
	} else {
		p.BundlesRead = true
		for _, b := range bundles {
			have[b.Name] = b.Revision
		}
	}
	urls := s.platformURLs(*in)
	for _, n := range s.catalog.Names() {
		m, _, err := s.catalog.Get(n)
		if err != nil {
			panic(err)
		}
		keys, err := s.catalog.SetKeys(n)
		if err != nil {
			panic(err)
		}
		rev, installed := have[n]
		var link string
		if installed && len(urls[n]) > 0 {
			link = openPath(in.ID, n)
		}
		tr := toolRow{URL: link, Name: n, Version: m.Version, Summary: m.Summary, Requires: strings.Join(m.Requires, ", "),
			Installed: installed, Revision: rev, SetKeys: keys, Title: platformTitle(n),
			listingInfo: s.listingInfoOf(m.Listing, "tools/"+n+"/", s.catalog.Verified(n))}
		if !installed {
			tr.First = firstWords(s.blocksFirst(n, func(b string) bool { _, ok := have[b]; return ok }), n)
		}
		p.Tools = append(p.Tools, tr)
	}
	s.render(w, status, "market", p)
}

// --- queueing ---

func (s *Server) queueRequest(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	again := func(status int, msg string) { s.renderMarket(w, r, in, status, msg) }
	action := r.PostForm.Get("action")
	bundle := r.PostForm.Get("bundle")
	// Removing a platform tool can delete its data, so only a team admin
	// may; installing or upgrading one is a developer action.
	if action == "remove" && !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	if action != "add" && action != "upgrade" && action != "remove" {
		again(http.StatusBadRequest, "Choose install, upgrade or remove.")
		return
	}
	keys, err := s.catalog.SetKeys(bundle)
	if err != nil { // not in the catalog
		again(http.StatusBadRequest, "That tool is not in the marketplace.")
		return
	}
	purge := r.PostForm.Get("purge") != ""
	if purge {
		if action != "remove" {
			again(http.StatusBadRequest, "Deleting a tool's data only goes with removing the tool.")
			return
		}
		if r.PostForm.Get("confirm") != bundle {
			again(http.StatusBadRequest, "Nothing was queued. To delete "+bundle+"'s data too, tick the box and type its name, "+bundle+", exactly. The data cannot be brought back.")
			return
		}
	}
	var set map[string]string
	for name := range r.PostForm {
		if !strings.HasPrefix(name, "set.") {
			continue
		}
		key := strings.TrimPrefix(name, "set.")
		declared := false
		for _, k := range keys {
			declared = declared || k == key
		}
		if !declared {
			again(http.StatusBadRequest, bundle+" has no setting called "+shorten(key)+". Nothing was queued.")
			return
		}
		v := strings.TrimSpace(r.PostForm.Get(name))
		if v == "" {
			continue
		}
		if len(v) > maxSetValue {
			again(http.StatusBadRequest, "The value for "+key+" is too long. Nothing was queued.")
			return
		}
		if set == nil {
			set = map[string]string{}
		}
		set[key] = v
	}
	if action != "add" && len(set) > 0 {
		again(http.StatusBadRequest, "Settings only go with installing a tool. Nothing was queued.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	installed, err := c.ListBundles(ctx)
	if err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	have := false
	there := map[string]bool{}
	for _, b := range installed {
		have = have || b.Name == bundle
		there[b.Name] = true
	}
	if action == "add" && have {
		again(http.StatusConflict, bundle+" is already installed on this install. Use Upgrade or Remove.")
		return
	}
	if action != "add" && !have {
		again(http.StatusConflict, bundle+" is not installed on this install, so there is nothing to "+action+".")
		return
	}
	// What it requires and the workspace lacks goes first, in Deploy's
	// order. The installer takes requests one at a time, oldest first, so
	// each is installed before the next starts.
	var done []string
	if action == "add" {
		first := s.blocksFirst(bundle, func(b string) bool { return there[b] })
		if b, need, have, small := s.tooSmall(r, in, append(first, bundle)); small {
			msg := platformTitle(b) + " needs more room than this workspace has, so nothing was queued. Install it on another workspace, or ask us for more room."
			if s.teamSeesSizes(r) {
				msg = fmt.Sprintf("%s needs a server with at least %d CPUs and %d GB of memory. This workspace's server has %d CPUs and %d GB, so nothing was queued. Install it on a workspace with a larger server.",
					platformTitle(b), need.cpus, need.gb, have.cpus, have.gb)
			}
			if b != bundle {
				msg = "Installing " + platformTitle(bundle) + " installs " + platformTitle(b) + " first. " + msg
			}
			again(http.StatusConflict, msg)
			return
		}
		for _, b := range first {
			_, err := c.QueueInstall(ctx, queueInput("add", b, nil, false, st.account.Email))
			if client.StatusCode(err) == http.StatusConflict {
				continue // a request for it is already waiting or running
			}
			if err != nil {
				status, msg := s.queueProblem(r, in, err, b)
				again(status, platformTitle(b)+" could not be queued, and "+platformTitle(bundle)+" needs it first. "+msg+" "+alreadyQueued(done, bundle))
				return
			}
			s.audit(st.account.ID, "install_request_queued", "install "+in.ID+" add "+b+" before "+bundle)
			done = append(done, b)
		}
	}
	req, err := c.QueueInstall(ctx, queueInput(action, bundle, set, purge, st.account.Email))
	if err != nil {
		status, msg := s.queueProblem(r, in, err, bundle)
		if len(done) > 0 {
			msg += " " + alreadyQueued(done, bundle)
		}
		again(status, msg)
		return
	}
	s.audit(st.account.ID, "install_request_queued", "install "+in.ID+" "+action+" "+bundle)
	rid := linkableRequestID(req.ID)
	if rid == "" {
		again(http.StatusBadGateway, "The gateway queued the request but answered in a way this console does not understand. Look at the install's page for its state.")
		return
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/requests/"+url.PathEscape(rid), http.StatusSeeOther)
}

// alreadyQueued says which blocks were queued before bundle was refused.
func alreadyQueued(done []string, bundle string) string {
	if len(done) == 0 {
		return "Nothing was queued."
	}
	return "Already queued: " + blockNames(done) + ". " + platformTitle(bundle) + " was not queued."
}

// queueProblem is the plain sentence for a gateway that refused a request.
func (s *Server) queueProblem(r *http.Request, in *Install, err error, bundle string) (int, string) {
	if msg, ok := s.hostedKeyProblem(r, in, err); ok {
		return http.StatusBadGateway, msg
	}
	switch client.StatusCode(err) {
	case http.StatusConflict:
		return http.StatusConflict, "A request for " + bundle + " is already waiting or running on this install. Wait for it to finish, then try again."
	case http.StatusBadRequest:
		return http.StatusBadRequest, "The gateway refused the request: " + shorten(err.Error())
	}
	return http.StatusBadGateway, gatewayReadProblem(err)
}

// --- one request ---

func (s *Server) requestPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	rid := r.PathValue("rid")
	notFound := func() {
		s.message(w, http.StatusNotFound, "Request not found", "This install has no request at this address. Go back to the install to see its recent requests.")
	}
	if linkableRequestID(rid) == "" {
		notFound()
		return
	}
	row := rowOf(*in)
	p := page{Title: "Install request", Account: st.account, CSRF: st.session.CSRF, Install: &row}
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "request", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	reqs, err := c.ListInstalls(ctx, maxRequestScan)
	if err != nil {
		p.Reach = s.reachNoteOf(r, in, err)
		s.render(w, http.StatusOK, "request", p)
		return
	}
	reqs = reqs[:min(len(reqs), maxRequestScan)]
	for _, q := range reqs {
		if q.ID != rid {
			continue
		}
		rr := requestRowOf(q)
		switch q.State {
		case "pending", "running":
			p.Refresh = true
			seen := q.HeartbeatAt
			if seen.IsZero() {
				seen = q.StartedAt
			}
			if seen.IsZero() {
				seen = q.UpdatedAt
			}
			if seen.IsZero() {
				seen = q.CreatedAt
			}
			quiet := s.now().Sub(seen) > agentQuiet
			// The agent on the box is the customer's to look after only on
			// a server they run; on one we host it is ours, so the hint
			// goes to site admins and the log.
			agentHint := ""
			switch {
			case q.State == "running" && quiet:
				agentHint = "The agent on the box stopped reporting on this request. Check it with: journalctl -u hatchyard-agent"
			case quiet && !s.agentAlive(reqs):
				agentHint = "No agent has picked this up yet. On the box, run: sudo hatchyard agent install"
			}
			switch {
			case agentHint != "" && s.hosted(r.Context(), in):
				rr.OpHint = agentHint
				s.log.WarnContext(r.Context(), "a request waits on the agent of a hosted workspace", "install_id", in.ID, "request", q.ID, "hint", agentHint)
			case agentHint != "":
				rr.Hint = agentHint
			default:
				if ahead, ok := requestAhead(reqs, q); ok && q.State == "pending" {
					rr.Hint = "Waiting for " + ahead + " to finish installing first."
				}
			}
		}
		p.Request = &rr
		s.render(w, http.StatusOK, "request", p)
		return
	}
	notFound()
}

// agentAlive reports whether any request shows the agent at work within
// agentQuiet: a heartbeat, a start, or a request it finished.
func (s *Server) agentAlive(reqs []gateway.InstallRequest) bool {
	for _, q := range reqs {
		at := q.HeartbeatAt
		if q.StartedAt.After(at) {
			at = q.StartedAt
		}
		if (q.State == "done" || q.State == "failed") && q.UpdatedAt.After(at) {
			at = q.UpdatedAt
		}
		if !at.IsZero() && s.now().Sub(at) <= agentQuiet {
			return true
		}
	}
	return false
}

// requestAhead names what an earlier request, waiting or running, is
// installing: the installer takes them one at a time, oldest first, so q
// waits for it.
func requestAhead(reqs []gateway.InstallRequest, q gateway.InstallRequest) (string, bool) {
	var ahead *gateway.InstallRequest
	for i := range reqs {
		e := &reqs[i]
		if e.ID == q.ID || (e.State != "pending" && e.State != "running") || !e.CreatedAt.Before(q.CreatedAt) {
			continue
		}
		// The one being worked on first, else the newest before q.
		if ahead == nil || (e.State == "running" && ahead.State != "running") ||
			(e.State == ahead.State && e.CreatedAt.After(ahead.CreatedAt)) {
			ahead = e
		}
	}
	if ahead == nil {
		return "", false
	}
	if ahead.Kind == "recipe" {
		return "another app", true
	}
	return platformTitle(ahead.Bundle), true
}

// queueInput is the request the console queues. requested_by names the
// account, so the gateway's log says who asked.
func queueInput(action, bundle string, set map[string]string, purge bool, email string) gateway.InstallInput {
	return gateway.InstallInput{Action: action, Bundle: bundle, Set: set, Purge: purge, RequestedBy: "console:" + normalizeEmail(email)}
}
