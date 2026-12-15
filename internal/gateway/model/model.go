// Package model holds the types the gateway packages share. It is a leaf:
// it imports nothing of Hatchyard, so store and gateway can both depend on it
// without a cycle. Package gateway re-exports every name as an alias.
package model

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Tool is one MCP tool exposed by a bundle. Its name is "<bundle>.<snake_case>".
// Either Handler runs in-process (bundles built into the binary and tests) or
// Upstream describes how an Executor reaches the tool's API.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	// Upstream is raw JSON with a required "kind" field; the executor
	// registered for that kind interprets the rest. Optional "auth": {"secret":
	// "<name>", ...} names the bundle secret the gateway resolves for the call.
	Upstream json.RawMessage `json:"upstream,omitempty"`
	// Handler, when set, runs the tool in-process; it is never stored.
	Handler func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) `json:"-"`
	// MaxWait lets an in-process tool that waits for something (a build)
	// run longer than the default call limit, up to the gateway's
	// MaxUpstreamWait. It is never stored.
	MaxWait time.Duration `json:"-"`
}

// HandlerContext is what an in-process tool gets. It is a plain alias so test
// bundles need no import beyond this package.
type HandlerContext = interface{ Done() <-chan struct{} }

// Bundle is a registered bundle: its tools and the scopes a key can be granted.
// Every scope lists tool names; every tool must appear in at least one scope.
type Bundle struct {
	Name     string              `json:"name"`
	Revision int                 `json:"revision,omitempty"`
	Tools    []Tool              `json:"tools"`
	Scopes   map[string][]string `json:"scopes"`
	// GrantOnly names scopes that carry no tools: they exist so a key can be
	// granted a right the gateway checks itself (scans:report).
	GrantOnly []string `json:"grant_only,omitempty"`
}

// Key is a client key as stored: never the plain key, only its hash.
type Key struct {
	ID         int64     `json:"-"`
	Name       string    `json:"name"`
	Grants     []string  `json:"grants"` // "<bundle>:<scope>", "operator" or "observer"
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
	Revoked    bool      `json:"revoked"`
	// ExpiresAt, when set, is when the key stops working.
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// Member is set only on the principal of a console-issued access
	// token (gateway/tokens.go): the member's account id, the token's
	// sub. Such a key has no store row, its Name is "member:<sub>", and
	// it never carries the operator, observer or agent grant.
	Member string `json:"member,omitempty"`
	// ClientID is the token's client_id: the OAuth client it was issued
	// to. Set with Member only.
	ClientID string `json:"client_id,omitempty"`
	// Role is a token's role claim (RoleAdmin and so on); "" for a key.
	Role string `json:"role,omitempty"`
	// The change queue (gateway/changes_authority.go). Owner is the
	// console account that made a hy_ key ("" for a key made on the box);
	// ChangeMode is ChangeModeAdmin or ChangeModeRequest, for a token
	// request when its chg claim says so or its role is not admin;
	// ChangeApps, when not empty, are the only apps a key in admin mode
	// has free rein on (it requests for the others); ChangeApproverSet is
	// who approves the key's changes; MayApprove is the owner's switch
	// that lets an admin's key approve others' changes.
	Owner             string   `json:"owner,omitempty"`
	ChangeMode        string   `json:"change_mode,omitempty"`
	ChangeApps        []string `json:"change_apps,omitempty"`
	ChangeApproverSet string   `json:"change_approver_set,omitempty"`
	MayApprove        bool     `json:"may_approve,omitempty"`
}

// Status is the outcome of one audited call.
type Status string

const (
	StatusOK              Status = "ok"
	StatusRefused         Status = "refused"
	StatusUnauthenticated Status = "unauthenticated"
	StatusRevoked         Status = "revoked"
	StatusRateLimited     Status = "rate_limited"
	StatusUpstreamError   Status = "upstream_error"
	StatusUpstreamTimeout Status = "upstream_timeout"
	StatusHandlerError    Status = "handler_error"
	StatusNotFound        Status = "not_found"
	StatusStarted         Status = "started" // the row written before a call runs
)

// Call is one audit row. ArgsSummary is already redacted and truncated.
type Call struct {
	ID          int64     `json:"id,omitempty"`
	At          time.Time `json:"at"`
	KeyName     string    `json:"key_name"`
	Tool        string    `json:"tool"`
	ArgsSummary string    `json:"args_summary,omitempty"`
	Status      Status    `json:"status"`
	Error       string    `json:"error,omitempty"`
	DurationMS  int64     `json:"duration_ms"`
	// Bundle is the tool's bundle, the part of Tool before the first dot.
	// It is empty for a request refused before it named a tool (Tool is
	// then the request's path, such as /mcp).
	Bundle string `json:"bundle,omitempty"`
	// Result is Status in one of four words: ok, error, denied or running
	// (ResultOf). Filled in when the row is read.
	Result string `json:"result,omitempty"`
	// Allowed is false when the gateway refused the call itself: no grant,
	// no such tool, a bad or revoked key, or over the rate limit. Filled in
	// when the row is read.
	Allowed bool `json:"allowed"`
	// UpstreamStatus is the HTTP status the tool's API failed with, or 0.
	UpstreamStatus int `json:"upstream_status,omitempty"`
	// TraceID matches the gateway's log lines for the request.
	TraceID string `json:"trace_id,omitempty"`
	// RequestBytes and ResponseBytes are how big the call's arguments and
	// the tool's answer were, in bytes; 0 when it had none, and for rows
	// from before they were counted.
	RequestBytes  int64 `json:"request_bytes,omitempty"`
	ResponseBytes int64 `json:"response_bytes,omitempty"`
	// Member is the account id (the token's sub) of a call made with a
	// console-issued access token, and ClientID the OAuth client the
	// token was issued to; both are empty for a call made with a key.
	Member   string `json:"member,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	// InstallID is the stack the gateway serves. One gateway serves one
	// stack, so all its rows have the same one; it is filled in when rows
	// are read through the API, so a row can be understood on its own.
	InstallID string `json:"install_id,omitempty"`
}

// CallFilter narrows ListCalls. Zero values mean "any". Results are newest first.
type CallFilter struct {
	KeyName string
	Since   time.Time
	Limit   int
	// Tool and Bundle match exactly.
	Tool   string
	Bundle string
	// Result is ok, error, denied or running, or one exact Status.
	Result string
	// Until keeps rows before this time: Since is inclusive, Until is not.
	Until time.Time
	// Before is the Next cursor of an earlier CallPage: only rows older
	// than that page's last row.
	Before string
	// Keys, when not nil, keeps only the rows of these key names (any of
	// them); an empty, non-nil list keeps none. KeyName, when also set,
	// must match as well.
	Keys []string
	// TokenMembers, with Keys set, also keeps the rows of console-issued
	// access tokens' principals (key names member:<sub>).
	TokenMembers bool
	// ExcludeInternal leaves out the calls of internal keys (KeyKindOf):
	// the operator's, observers', the box's agent and the tool keys made
	// for installed bundles, and rows with no known key. What is left are
	// the calls of members' own keys and of members' access tokens.
	ExcludeInternal bool
	// GroupByKey (CallStats only) adds the numbers per key and per key
	// and day.
	GroupByKey bool
	// Days (CallStats only), 1 to MaxCallDays, asks for the last Days UTC
	// days, today included, from the daily roll-up; Since, Until and
	// Result must then be unset.
	Days int
}

// Executor runs tools whose Upstream has its Kind. The gateway resolves the
// secret named by upstream "auth.secret" and passes its plaintext; it sets the
// call deadline on ctx. A non-2xx answer is returned as *UpstreamError with the
// body already truncated and free of the secret; a deadline is returned as
// context.DeadlineExceeded so the audit row can tell the two apart.
type Executor interface {
	Kind() string
	Invoke(ctx context.Context, upstream json.RawMessage, secret string, args json.RawMessage) (json.RawMessage, error)
}

// UpstreamError is a tool API answering with a failure status.
type UpstreamError struct {
	Status int
	Body   string // at most 500 characters, secrets removed
}

func (e *UpstreamError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("the tool answered with status %d", e.Status)
	}
	return fmt.Sprintf("the tool answered with status %d: %s", e.Status, e.Body)
}

// IsOperator reports whether the key carries the operator grant, which opens
// the operator API and gives no tool access.
func (k Key) IsOperator() bool {
	if k.Member != "" {
		return false
	}
	for _, g := range k.Grants {
		if g == "operator" {
			return true
		}
	}
	return false
}

// IsObserver reports whether the key carries the observer grant, which
// opens only the read-only part of the operator API.
func (k Key) IsObserver() bool {
	if k.Member != "" {
		return false
	}
	for _, g := range k.Grants {
		if g == "observer" {
			return true
		}
	}
	return false
}

// Scan is one scan result posted by a pipeline (the Jenkins bundle) for a
// commit, and optionally the image built from it.
type Scan struct {
	ID        int64       `json:"id,omitempty"`
	Repo      string      `json:"repo"`            // org/name
	Commit    string      `json:"commit"`          // 40 hex
	Image     string      `json:"image,omitempty"` // registry reference, usually by digest
	Verdict   string      `json:"verdict"`         // clean | findings | blocked | error
	Blocking  bool        `json:"blocking"`        // the policy stopped the deploy
	Summary   ScanSummary `json:"summary"`
	ReportURL string      `json:"report_url,omitempty"`
	Findings  []Finding   `json:"findings,omitempty"` // at most MaxFindings; Truncated says if more were cut
	Truncated bool        `json:"truncated,omitempty"`
	// Vulnerabilities are trivy's vulnerability findings, every severity,
	// most severe first, at most MaxVulnerabilities; nil (null) for a scan
	// that sent none, such as one stored before they were kept. Secret
	// findings are never listed, only counted in Summary.Secrets.
	Vulnerabilities []Vulnerability `json:"vulnerabilities"`
	// VulnerabilitiesTruncated says entries were cut from Vulnerabilities.
	VulnerabilitiesTruncated bool `json:"vulnerabilities_truncated"`
	// VulnerabilitiesKnown says the scan sent its vulnerability list and
	// full counts by severity: false for a scan stored before they were
	// kept, whose list is null and whose new counts read 0.
	VulnerabilitiesKnown bool      `json:"vulnerabilities_known"`
	ReceivedAt           time.Time `json:"received_at"`
	KeyName              string    `json:"key_name,omitempty"` // the key that reported it
}

// ScanSummary counts findings by kind. In a scan with VulnerabilitiesKnown,
// each vulnerability is counted once, by its own severity: Critical, High,
// Medium, Low and Unknown, and Vulnerabilities is all of them, whatever was
// cut from the list; CriticalFixed is the CRITICAL ones with a fixed
// version. In an older scan High also counted the CRITICAL ones without a
// fixed version, and Critical, Medium, Low, Unknown and Vulnerabilities
// read 0. Every count is an integer, so the summary reads as a map of
// numbers.
type ScanSummary struct {
	Secrets         int `json:"secrets"`
	CriticalFixed   int `json:"critical_fixed"`
	High            int `json:"high"`
	Misconfig       int `json:"misconfig"`
	CodeErrors      int `json:"code_errors"`
	CodeWarnings    int `json:"code_warnings"`
	Critical        int `json:"critical"`
	Medium          int `json:"medium"`
	Low             int `json:"low"`
	Unknown         int `json:"unknown"`
	Vulnerabilities int `json:"vulnerabilities"`
}

// Vulnerability is one of trivy's vulnerability findings, as a scan
// result keeps it. Severity is critical, high, medium, low or unknown;
// Fixed is "" when no fixed version exists; URL is the advisory, only
// https on a known advisory host, else "".
type Vulnerability struct {
	ID        string `json:"id"`
	Package   string `json:"package"`
	Installed string `json:"installed"`
	Fixed     string `json:"fixed"`
	Severity  string `json:"severity"`
	URL       string `json:"url"`
	Target    string `json:"target"`
}

// Finding is one line of a scan report, in words a person can act on.
type Finding struct {
	Scanner  string `json:"scanner"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Location string `json:"location,omitempty"`
	Fix      string `json:"fix,omitempty"`
}

// MaxFindings is how many findings one scan row keeps.
const MaxFindings = 200

// MaxVulnerabilities is how many vulnerabilities one scan result keeps.
const MaxVulnerabilities = 500

// InstallInput is what a caller asks the install queue for. The gateway only
// stores it; the installer agent on the box runs it.
type InstallInput struct {
	// Kind is "bundle" (the default), "recipe", "template", "backup",
	// "policy", "upgrade" or "park". A recipe request names an app record by its
	// id (App); the recipe, size and settings come from that record, never
	// from the request. A policy request has action "set" and one set key,
	// "retain_days" (1 to 3650, as text). An upgrade request has action
	// "run" and Version. A park request has action "run" and ReportURL.
	Kind        string            `json:"kind,omitempty"`
	Action      string            `json:"action"` // add, upgrade or remove; now or restore (backup); set (policy); run (upgrade)
	Bundle      string            `json:"bundle,omitempty"`
	App         string            `json:"app,omitempty"`
	Set         map[string]string `json:"set,omitempty"`
	Purge       bool              `json:"purge,omitempty"`
	RequestedBy string            `json:"requested_by,omitempty"`
	// Template is a {kind: template} add request's cluster work. The
	// gateway and the agent both check it against the template built into
	// the binary.
	Template *TemplateWork `json:"template,omitempty"`
	// Version is a {kind: upgrade} request's Hatchyard release, such as
	// v0.3.12: the installer agent installs that release's hatchyard on
	// the box and runs its hatchyard upgrade.
	Version string `json:"version,omitempty"`
	// ReportURL is a {kind: park} request's report address: park stops
	// the gateway, so the installer agent POSTs the outcome there
	// (gateway.ParkReport), signed with the operator key.
	ReportURL string `json:"report_url,omitempty"`
}

// InstallUpdate is what the agent reports on a request it holds.
type InstallUpdate struct {
	State    string `json:"state"` // running (a heartbeat), done or failed
	Progress string `json:"progress,omitempty"`
	Message  string `json:"message,omitempty"`
	// Blocks, on a finished upgrade request, is what the upgrade did to
	// each installed building block that had a newer version.
	Blocks []BlockUpgrade `json:"blocks,omitempty"`
}

// BlockUpgrade is what a Hatchyard upgrade did to one installed building
// block whose shipped version was newer than the one it ran. A block that
// failed keeps running its old version; the platform upgrade stands.
type BlockUpgrade struct {
	Bundle string `json:"bundle"`
	// From and To are the version and revision before and after, such as
	// "1.22.6 revision 5".
	From  string `json:"from"`
	To    string `json:"to"`
	State string `json:"state"` // upgraded or failed
	// Message says why it failed and what to do; empty when upgraded.
	Message string `json:"message,omitempty"`
}

// MaxBlockUpgrades is how many BlockUpgrade entries a request keeps.
const MaxBlockUpgrades = 50

// InstallRequest is one queued request and where it stands.
type InstallRequest struct {
	ID        string `json:"id"`
	InstallID string `json:"install_id"`
	Nonce     string `json:"nonce"`
	Kind      string `json:"kind"` // bundle, recipe, template, backup, policy, upgrade or park
	Action    string `json:"action"`
	Bundle    string `json:"bundle"`
	App       string `json:"app,omitempty"`    // a recipe request's app id
	Recipe    string `json:"recipe,omitempty"` // a recipe request's recipe@version, from the app record
	// RecipeSHA256, on an upgrade to a newer revision (Gateway.UpgradeApp),
	// is the digest of the recipe to deploy: the app record's UpgradeTo.
	// Empty on every other request, which deploys the recorded revision.
	RecipeSHA256 string `json:"recipe_sha256,omitempty"`
	// Template is a template add request's cluster work.
	Template *TemplateWork `json:"template,omitempty"`
	// Version is an upgrade request's Hatchyard release, such as v0.3.12.
	// It is kept in Set under "version" and filled from there.
	Version string `json:"version,omitempty"`
	// ReportURL is a park request's report address. It is kept in Set
	// under "report_url" and filled from there.
	ReportURL   string            `json:"report_url,omitempty"`
	Set         map[string]string `json:"set"`
	Purge       bool              `json:"purge"`
	RequestedBy string            `json:"requested_by"`
	KeyName     string            `json:"key_name"`
	State       string            `json:"state"` // held, pending, running, done or failed
	// ChangeID is the change a held request (InstallHeld) waits for; 0
	// for a request no change holds.
	ChangeID int64  `json:"change,omitempty"`
	Progress string `json:"progress,omitempty"`
	Message  string `json:"message,omitempty"`
	// Blocks, on an upgrade request the agent finished, is what the
	// upgrade did to each building block with a newer version: upgraded or
	// failed. Empty when none was newer, and on other requests.
	Blocks      []BlockUpgrade `json:"blocks,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	StartedAt   time.Time      `json:"started_at,omitzero"`   // when an agent was handed the request
	HeartbeatAt time.Time      `json:"heartbeat_at,omitzero"` // the agent's last report
	LeaseUntil  time.Time      `json:"lease_until,omitzero"`
	FinishedAt  time.Time      `json:"finished_at,omitzero"`
	Heartbeats  int            `json:"-"`
	// TraceID is the trace of the request that queued this one, so a
	// failure on the box can be followed back to the click. Empty for
	// requests queued before it was kept.
	TraceID string `json:"trace_id,omitempty"`
	// RequestID is the X-Request-ID of the request that queued this one:
	// the agent's lines about it and its reports carry it too. Empty for
	// requests queued before it was kept.
	RequestID string `json:"request_id,omitempty"`
}

// App is a recipe installed (or to be installed) on this stack: one app,
// one namespace. The console records it; the agent on the box deploys it
// and reports its state. It holds no secret: credentials sit sealed in the
// gateway's secret store under the app, and only their names show here.
type App struct {
	// ID is the app's random id, used in every route and request.
	ID     string `json:"id"`
	Name   string `json:"name"`
	Recipe string `json:"recipe"`
	// Template, for a template install, names the template built into the
	// binary; Recipe is then empty. Its values are "input.<name>" for the
	// template's inputs and "<type>.<field>" for its credentials.
	Template       string `json:"template,omitempty"`
	RecipeVersion  string `json:"recipe_version"`
	RecipeRevision int    `json:"recipe_revision"`
	RecipeSHA256   string `json:"recipe_sha256"`
	// UpgradeTo is the newer revision an upgrade request is moving the app
	// to (Gateway.UpgradeApp). The record's Recipe* fields change to it
	// only once the agent reports the upgraded app running; a failure
	// clears it and the record stays on the revision that runs.
	UpgradeTo *AppRevision `json:"upgrade_to,omitempty"`
	// Withdrawn is set when the revision the app runs was withdrawn
	// (catalog spec 2.8): why, what to do, and the revision to upgrade
	// to. The gateway fills it from the recipes built into it each time it
	// answers; it is never stored.
	Withdrawn *AppWithdrawn `json:"withdrawn,omitempty"`
	// NotInCatalog is set when the app's recipe is no longer built into
	// this gateway (it was taken out of the catalog). The app keeps
	// running and can be removed, but not upgraded or installed again.
	// Filled like Withdrawn; never stored.
	NotInCatalog bool              `json:"not_in_catalog,omitempty"`
	Namespace    string            `json:"namespace"`
	Size         string            `json:"size"`
	Config       map[string]string `json:"config"`
	// State is new (recorded, never deployed), installing, running,
	// needs-setup (deployed but private: its first-run setup is not done),
	// sleeping (stopped after no requests for its sleep time; the next
	// request or a wake starts it), stopped (stopped by a person through
	// the API; only a start brings it back, never a visit), failed,
	// removing or removed.
	State string `json:"state"`
	// Sleep is how long the app may go without a request before it
	// sleeps ("30m", "2h") or "never": the value in effect, which the
	// gateway works out on every answer. SleepSource says where it comes
	// from: "recipe" (the recipe's sleep:, its category, or the default),
	// "app" (set for this app through the API), "template" (built from
	// source: always on) or "stack" (another app of the stack calls it
	// inside the server, where no request can wake it: always on).
	Sleep       string `json:"sleep,omitempty"`
	SleepSource string `json:"sleep_source,omitempty"`
	// SleepOverride is the app's own sleep value set through the API
	// ("" means none). The gateway keeps it; answers show Sleep.
	SleepOverride string `json:"-"`
	// LastRequest is when the gateway last saw a request reach the app
	// through Traefik, or the app start running; zero when unknown. A
	// gateway restart counts as a request, so it is never too early.
	LastRequest time.Time `json:"last_request,omitzero"`
	// Asleep is set while the app sleeps or wakes; nil while it runs.
	Asleep *AppAsleep `json:"-"`
	// Stopped is set while a person has the app stopped (gateway/appctl.go);
	// nil otherwise. StoppedAt is when it stopped, for answers.
	Stopped   *AppStopped `json:"-"`
	StoppedAt time.Time   `json:"stopped_at,omitzero"`
	// DeployPending says a change saved while the app was stopped (its
	// domains, or a deploy that was refused) is deployed once a start
	// brings it back; the gateway queues that deploy itself.
	DeployPending bool `json:"deploy_pending,omitempty"`
	// SetupStopped is set on the API's reads of a template install that
	// an AI started (templates.install) whose install run stopped on a
	// failed step: why, in the customer's words. It needs their input
	// then, whatever State says, until the install is tried again. It
	// never holds what the AI does about it, and is never stored.
	SetupStopped string    `json:"setup_stopped,omitempty"`
	Message      string    `json:"message,omitempty"`
	Hosts        []string  `json:"hosts"`
	CreatedBy    string    `json:"created_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	// Credentials lists the names of the credential fields stored for the
	// app ("<need>.<field>"), never their values.
	Credentials []string `json:"credentials"`
	// Placed says the app's namespace exists on the box (the agent made it
	// and has not removed it). DataKept says a remove kept its volumes.
	Placed   bool `json:"placed"`
	DataKept bool `json:"data_kept"`
	// ExtraHosts are domains of the app's own (www.example.org), served
	// beside the names Hatchyard gives it once the next deploy applies them.
	// Hosts lists what is served now.
	ExtraHosts []string `json:"extra_hosts"`
	// Prefixes are the host prefixes the gateway chose for the app's public
	// ports when it recorded it, by port name (recipes.ChoosePrefixes): the
	// recipe's own when free, else one of the app's. They never change, so
	// the app keeps its address through upgrades and new installs. Empty
	// for an app recorded before they were kept: it has the recipe's.
	Prefixes map[string]string `json:"prefixes,omitempty"`
	// Outputs lists the names of the bootstrap outputs kept for the app
	// (admin_username, api_token…), never their values.
	Outputs []string `json:"outputs,omitempty"`
	// Login is "ready" when the bootstrap made an admin login nobody has
	// seen yet, "revealed" once it was shown, and "" when there is none.
	Login string `json:"login,omitempty"`
	// Setup is "legacy" for an app installed before automatic setup
	// existed: its admin was made by hand then.
	Setup string `json:"setup,omitempty"`
	// RevealToken is the one-time token that opens the admin login. Only
	// the answer to the create request carries it, to the console that
	// made the app.
	RevealToken string `json:"reveal_token,omitempty"`
	// SetupToken is the app's token for private setup sessions
	// (SetupSessionInput). Like RevealToken, only the create answer
	// carries it.
	SetupToken string `json:"setup_token,omitempty"`
	// Wires are the values this app takes from other apps on the stack
	// (an app stack's wire:, section 8 of the templates spec): where each
	// goes and where it comes from, never the value. The gateway resolves
	// them for the agent only, and this app may reach each giving app's
	// main port inside the cluster.
	Wires []AppWire `json:"wires,omitempty"`
	// ReachedBy are the apps that take a value from this one, and so may
	// reach its main port inside the cluster. The gateway works them out
	// from the other apps' wires; nobody sets them.
	ReachedBy []AppPeer `json:"reached_by,omitempty"`
	// Dependencies are the recipes the app's recipe requires, in recipe
	// order, each with how it is met (shared or an instance of its own).
	// The gateway keeps what it decided at install; an app recorded
	// before shared databases existed, or a requirement a later revision
	// added, has an instance of its own (Shared false).
	Dependencies []AppDependency `json:"dependencies,omitempty"`
	// AllowMode says who can reach the app's addresses: "anyone", or
	// "networks" for only the networks in AllowFrom (allow.go). The
	// gateway always answers one of the two, so a client that reads ""
	// talks to a gateway from before the choice existed. With "networks"
	// an empty AllowFrom means nobody can reach the app yet.
	AllowMode string       `json:"allow_mode"`
	AllowFrom []AllowEntry `json:"allow_from"`
	// TunnelWorkspace and TunnelBlock, set by the gateway only on the API
	// read of one app (GET /api/apps/{id}, which the agent's engine
	// deploys from) reached only through the private network, and never
	// stored, are
	// the workspace's key in the tunnel and its block there ("100.96.7.0/24"),
	// once the tunnel has said it. The engine then routes the app on the
	// tunnel's entry point behind that block; while they are empty the app
	// is reachable by nobody (generate.Reach).
	TunnelWorkspace string `json:"tunnel_workspace,omitempty"`
	TunnelBlock     string `json:"tunnel_block,omitempty"`
	// Access says who may open the app (access.go): "anyone", or
	// "members" for the team's members only, after a Hatchyard sign-in.
	// The gateway always answers one of the two, so a client that reads ""
	// talks to a gateway from before the door existed. MemberScope says
	// who on the team may open it with "members": "team" for everyone,
	// "listed" for only the account ids in Members (none listed: team
	// admins only). Team admins always may. The gateway always answers
	// one of the two.
	Access      string  `json:"access"`
	MemberScope string  `json:"member_scope"`
	Members     []int64 `json:"members"`
	// Roles are the people whose role on this app differs from their team
	// role, by email in lower case: admin, developer or reader. A person
	// not listed has their team role (a contributor is a reader). They are
	// what the app is told at sign-in with personal sign-in.
	Roles map[string]string `json:"roles"`
	// PersonalSignin is whether people sign in to the app as themselves
	// ("Sign in with Hatchyard", gateway/appaccounts.go). The gateway fills
	// it on every read; it is never stored here. SigninURL is where Open
	// goes while it is on: the app's own sign-in-with-Hatchyard address.
	PersonalSignin *AppPersonalSignin `json:"personal_signin,omitempty"`
	SigninURL      string             `json:"signin_url,omitempty"`
	// AccessFixed, set by the gateway on every read and never stored, says
	// "members" cannot be chosen on this server now: it has no door
	// client yet (sign-in is not turned on), or it is in IP mode.
	AccessFixed bool `json:"access_fixed,omitempty"`
	// AllowFixed, set by the gateway on every read and never stored, says
	// who can reach the app cannot be changed on this server (IP mode:
	// visitors arrive through the self-hoster's own proxy).
	AllowFixed bool `json:"allow_fixed,omitempty"`
	// Health is whether the app's public address answers, as the uptime
	// probe last saw it (gateway/probe.go). The gateway fills it on every
	// read; it is never stored here. State says what the gateway did;
	// Health says whether visitors get an answer.
	Health *AppHealth `json:"health,omitempty"`
}

// AppPersonalSignin is an app's personal sign-in. Available says its
// recipe can sign people in with Hatchyard; State is off, turning_on, on,
// turning_off or failed; Message says why, in a sentence, when there is
// something to say.
type AppPersonalSignin struct {
	Available bool   `json:"available"`
	State     string `json:"state"`
	Message   string `json:"message"`
}

// BundleView is GET /api/bundles/{name} for a building block that can
// sign people in (gitea, jenkins): the registered block, its personal
// sign-in, the people whose role in it differs from their team role (by
// email; empty for an observer key), and where Open goes while sign-in is
// on.
type BundleView struct {
	Bundle
	PersonalSignin *AppPersonalSignin `json:"personal_signin"`
	Roles          map[string]string  `json:"roles"`
	SigninURL      string             `json:"signin_url,omitempty"`
}

// BundleSigninSettings is what a building block's templates render its
// personal sign-in from (GET /api/bundles/{name}/signin-settings). It
// holds no secret: the client id and secret are in the Kubernetes Secret
// named Secret in the block's namespace, which the gateway writes, and
// the templates only point at it. Revision changes when the secret does,
// so the pods start again with the new one.
type BundleSigninSettings struct {
	On       bool   `json:"on"`
	Issuer   string `json:"issuer,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	Secret   string `json:"secret,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// AppWire is one value an app takes from another app on the same stack.
type AppWire struct {
	// To is where the value goes in this app: "<need>.<field>" of a
	// credential its recipe needs, "settings.<name>" of a secret setting,
	// or "config.<name>" of a plain setting (recipes.ParseWireTarget).
	To string `json:"to"`
	// From is the id of the app the value comes from.
	From string `json:"from"`
	// Value is one of that app's bootstrap outputs (api_token…), or url,
	// host or port: its address inside the cluster.
	Value string `json:"value"`
	// Port is the giving app's main port, which this app may reach; the
	// gateway fills it in on every answer.
	Port int `json:"port,omitempty"`
}

// AppAsleep is the gateway's record of a sleeping app (gateway/sleep.go):
// what it stopped and how to start it again.
type AppAsleep struct {
	// Phase is "sleeping" (stopped, its addresses answered by the
	// gateway) or "waking" (started again after a request; its addresses
	// go back to it once it is ready).
	Phase string `json:"phase"`
	// Since is when it went to sleep; WakeStarted when the wake began.
	Since       time.Time `json:"since"`
	WakeStarted time.Time `json:"wake_started,omitzero"`
	// Replicas are its workloads' replicas before it slept, by
	// "Kind/name": what a wake scales them back to.
	Replicas map[string]int32 `json:"replicas"`
	// DeployAfter is set while a person's start brings a stopped app
	// back (state "starting") and a change waits for it: the key that
	// asked for that change. Once the app runs the gateway queues its
	// deploy under that key.
	DeployAfter string `json:"deploy_after,omitempty"`
	// Resume, with ResumeMessage, is the state a person's start brings
	// the app back to once it is ready, when that is not running: an app
	// stopped while it waited for its setup goes back to needs-setup.
	Resume        string `json:"resume,omitempty"`
	ResumeMessage string `json:"resume_message,omitempty"`
}

// AppStopped is the gateway's record of an app a person stopped
// (gateway/appctl.go): what it stopped and how to start it again. Unlike a
// sleeping app, a visit never starts it.
type AppStopped struct {
	// Since is when it stopped; By the key that stopped it.
	Since time.Time `json:"since"`
	By    string    `json:"by,omitempty"`
	// Replicas are its workloads' replicas before it stopped, by
	// "Kind/name": what a start scales them back to.
	Replicas map[string]int32 `json:"replicas"`
	// DeployBy is set when a change waits for the start: domains saved,
	// or a deploy refused, while it was stopped. It is the key that asked;
	// the start carries it to AppAsleep.DeployAfter.
	DeployBy string `json:"deploy_by,omitempty"`
	// Resume, with ResumeMessage, is the state it was stopped in when that
	// was not running (needs-setup): a start brings it back to it, with
	// the message it had then.
	Resume        string `json:"resume,omitempty"`
	ResumeMessage string `json:"resume_message,omitempty"`
}

// AppDependency is one recipe the app requires, and how it is met: a
// database of the app's own on the server's shared instance (Shared, with
// Instance "postgres" or "mysql"), or an instance of the app's own in its
// namespace. The gateway decides when it records the app and keeps the
// decision: an app never moves between the two by itself.
type AppDependency struct {
	// As is the requirement's name in the recipe (requires[].as).
	As string `json:"as"`
	// Recipe is the recipe required.
	Recipe string `json:"recipe"`
	// Shared says the app has a database on the shared Instance.
	Shared   bool   `json:"shared"`
	Instance string `json:"instance,omitempty"`
	// Note says in plain words why a database is not shared, when it is
	// one Hatchyard could share.
	Note string `json:"note,omitempty"`
}

// AppPeer is another app allowed to reach this app's Port.
type AppPeer struct {
	App  string `json:"app"`
	Port int    `json:"port"`
}

// AppRevision is one revision of a recipe: its version, revision and the
// digest of its bytes (recipes.Digest).
type AppRevision struct {
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	SHA256   string `json:"sha256"`
}

// AppWithdrawn says the revision an app runs was withdrawn: a shipped
// revision that must not run any more, such as one whose upstream release
// was compromised.
type AppWithdrawn struct {
	// Version and Revision are the withdrawn revision: the one the app runs.
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	// Date is when it was withdrawn, YYYY-MM-DD.
	Date string `json:"date"`
	// Reason is why, in plain words.
	Reason string `json:"reason"`
	// Action is what to do besides upgrading, such as rotating the keys
	// the app could read.
	Action string `json:"action"`
	// UpgradeTo is the revision built into this gateway to upgrade to
	// (POST /api/apps/{id}/upgrade). It is always newer: only older
	// revisions can be withdrawn.
	UpgradeTo AppRevision `json:"upgrade_to"`
}

// AppUpgradeInput asks for an app to be upgraded to the newer revision of
// its recipe that this gateway carries. Nothing in it is a recipe: the
// bytes always come from the catalog built into the gateway. To and
// SHA256 are what the caller expects to upgrade to (the console's catalog
// entry, or hatchyard app upgrade --to); either one that does not match
// the gateway's own revision refuses the upgrade.
type AppUpgradeInput struct {
	To          string `json:"to,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
}

// AppUpgrade is the answer to an upgrade: the app (with UpgradeTo set),
// the queued request, and what the person should know before it runs.
type AppUpgrade struct {
	App     App            `json:"app"`
	Request InstallRequest `json:"request"`
	From    AppRevision    `json:"from"`
	To      AppRevision    `json:"to"`
	// Notes is the new revision's upgrade.notes: what to do or know
	// before upgrading to it.
	Notes string `json:"notes,omitempty"`
	// Strategy is how the new revision rolls out: bluegreen (the old
	// version serves until the new one is ready) or recreate (the app
	// stops, then starts on the new version).
	Strategy string `json:"strategy"`
	// BackupRequired says the agent backs the app up first and stops the
	// upgrade if that backup fails (upgrade.backup). Otherwise a backup is
	// still taken first when backups are set up, and a failed one is only
	// logged.
	BackupRequired bool `json:"backup_required"`
}

// AppLogin is an app's admin login, given once to the console (RevealAppLogin).
type AppLogin struct {
	Username string   `json:"username"`
	Password string   `json:"password"`
	URLs     []string `json:"urls"`
}

// SetupSessionInput asks for a private link to a manual app's own setup
// page. Token is the app's setup token, which only the create answer
// carried (App.SetupToken), so only the console that installed the app
// can ask. By names the person it is for, for the audit log.
type SetupSessionInput struct {
	By    string `json:"by"`
	Token string `json:"token"`
}

// SetupSession is a private, time-limited setup session: in the answer
// that makes one, URL carries its one-time entry link, which goes to the
// person's browser and nowhere else; GET /api/setup-session gives the live
// one without it. A stack has at most one: making one ends the one before,
// whose app's name is then in Ended.
type SetupSession struct {
	URL       string    `json:"url,omitempty"`
	AppID     string    `json:"app_id"`
	AppName   string    `json:"app_name"`
	ExpiresAt time.Time `json:"expires_at"`
	Ended     string    `json:"ended,omitempty"`
}

// URLs are the app's public addresses.
func (a App) URLs() []string {
	out := make([]string, 0, len(a.Hosts))
	for _, h := range a.Hosts {
		out = append(out, "https://"+h)
	}
	return out
}

// AppInput is what the console (or an AI through apps.install) asks for
// when it records an app.
type AppInput struct {
	Name   string `json:"name"`
	Recipe string `json:"recipe"`
	// Template records a template install instead of a recipe app; Recipe,
	// Size, Config and ExtraHosts are then empty.
	Template  string            `json:"template,omitempty"`
	Size      string            `json:"size"`
	Config    map[string]string `json:"config,omitempty"`
	CreatedBy string            `json:"created_by,omitempty"`
	// ExtraHosts are domains of the app's own; see App.ExtraHosts.
	ExtraHosts []string `json:"extra_hosts,omitempty"`
	// Hosts are a template install's public hosts, as its plan has them
	// (templates.Plan.Hosts). The gateway claims them with the app's record
	// and refuses the install when another app has one. A recipe app's
	// hosts are chosen by the gateway, so it gives none.
	Hosts []string `json:"hosts,omitempty"`
	// Prefixes are the host prefixes asked for, by port name, such as the
	// ones a template plan showed. They are a wish: the gateway takes one
	// only when its host is free, and picks a free one otherwise.
	Prefixes map[string]string `json:"prefixes,omitempty"`
	// Wires are values the app takes from other apps on the stack; see
	// App.Wires. Port is ignored: the gateway sets it.
	Wires []AppWire `json:"wires,omitempty"`
	// Access is who may open the app (App.Access): "anyone", "members",
	// or empty for the recipe's default (default_access), which is
	// anyone on a server without sign-in. A template install is anyone.
	Access string `json:"access,omitempty"`
}

// AppHostsInput sets an app's domains of its own (App.ExtraHosts), the
// whole list at once.
type AppHostsInput struct {
	ExtraHosts []string `json:"extra_hosts"`
}

// AppSecrets is what the agent, and only the agent, reads to deploy an
// app: the credentials bound to it, the values it generated earlier, and
// the app's private hash key (recipes.Inputs.InstallID).
type AppSecrets struct {
	HashKey   string                       `json:"hash_key"`
	Creds     map[string]map[string]string `json:"creds"`     // need -> field -> value
	Generated map[string]string            `json:"generated"` // name -> value
	// Outputs are the bootstrap outputs kept earlier: "<app>.<output>" -> value.
	Outputs map[string]string `json:"outputs"`
	// Login is the app's sign-in client while personal sign-in is on or
	// turning on (client_id, client_secret, issuer: recipes.Inputs.Login);
	// nil otherwise, and then the recipe's login.env is left out.
	Login map[string]string `json:"login,omitempty"`
}

// AppStatus is what the agent reports about an app it deploys.
type AppStatus struct {
	State   string   `json:"state"` // installing, running, needs-setup, failed, removing, removed
	Message string   `json:"message,omitempty"`
	Hosts   []string `json:"hosts,omitempty"`
	// Purged, with state removed, says the app's data went too, so the
	// gateway drops the values the agent generated as well.
	Purged bool `json:"purged,omitempty"`
	// Placed, while installing, says the app's namespace now exists.
	Placed bool `json:"placed,omitempty"`
	// DataKept, with state removed, says volumes were kept, until a remove
	// with purge.
	DataKept bool `json:"data_kept,omitempty"`
	// RecipeSHA256 is the digest of the recipe the agent deployed, sent
	// with running, needs-setup or failed at the end of an upgrade to a
	// newer revision. With running or needs-setup and the record's
	// UpgradeTo digest, the record moves to that revision; with failed, it
	// stays where it was.
	RecipeSHA256 string `json:"recipe_sha256,omitempty"`
}

// A vulnerability's severities.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	// SeverityUnknown is a vulnerability rated with none of the others.
	SeverityUnknown = "unknown"
)

// VulnerabilitySeverities are a vulnerability's severities, most severe
// first; any other is ranked as SeverityUnknown, the last.
var VulnerabilitySeverities = []string{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, SeverityUnknown}

// The caps of an upload of a website's files. Package upload checks them;
// the console, the client and the docs refer to these.
const (
	// UploadMaxFiles is the most files one upload may hold.
	UploadMaxFiles = 2000
	// UploadMaxFileBytes is the most one file may hold, after decoding.
	UploadMaxFileBytes = 5 << 20
	// UploadMaxTotalBytes is the most the kept files may hold together,
	// after decoding.
	UploadMaxTotalBytes = 25 << 20
	// UploadBodyMargin is the room a multipart upload's body has over
	// UploadMaxTotalBytes for its part headers, its paths, and the files
	// it skips.
	UploadBodyMargin = 4 << 20
	// UploadMaxPathBytes is the longest path a file may have, in bytes.
	UploadMaxPathBytes = 255
	// UploadMaxPathDepth is the most parts (folders and the file's own
	// name) a path may have.
	UploadMaxPathDepth = 20
)

// UploadSessionBegun answers sites.upload_begin: the upload's id, when it
// ends unless a part comes, and how much a part's files should hold as
// sent.
type UploadSessionBegun struct {
	UploadID     string    `json:"upload_id"`
	ExpiresAt    time.Time `json:"expires_at"`
	MaxPartBytes int       `json:"max_part_bytes"`
}

// UploadPartReceived answers sites.upload_part: the whole upload so far.
// Skipped is never null.
type UploadPartReceived struct {
	FilesReceived int             `json:"files_received"`
	BytesReceived int             `json:"bytes_received"`
	Skipped       []UploadSkipped `json:"skipped"`
	// OpenFiles are the files sent in pieces whose last piece has not
	// come; never null.
	OpenFiles []UploadOpenFile `json:"open_files"`
	ExpiresAt time.Time        `json:"expires_at"`
}

// UploadOpenFile is a file of an upload sent in pieces whose last piece
// has not come: the next piece's offset is BytesReceived.
type UploadOpenFile struct {
	Path          string `json:"path"`
	BytesReceived int    `json:"bytes_received"`
}

// UploadCancelled answers sites.upload_cancel: the upload ended and its
// files were deleted.
type UploadCancelled struct {
	UploadID  string `json:"upload_id"`
	Cancelled bool   `json:"cancelled"`
}

// The prefixes of an app's CreatedBy and an install's RequestedBy: then a
// key's name (an AI over MCP), or a console member.
const (
	RequestedByMCP     = "mcp:"
	RequestedByConsole = "console:"
)

// The reasons an uploaded file is skipped (UploadSkipped.Reason).
const (
	// UploadSkipIgnored: Git's folder, node_modules, macOS's extra files.
	UploadSkipIgnored = "ignored"
	// UploadSkipSecret: a file that holds keys or passwords, never
	// committed.
	UploadSkipSecret = "secret"
	// UploadSkipArchive: an archive, which is never expanded; upload the
	// files inside it instead.
	UploadSkipArchive = "archive"
)

// UploadSkipped is a file, or a folder, left out of an upload, and why
// (UploadSkipIgnored, UploadSkipSecret or UploadSkipArchive).
type UploadSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// UploadResult is the answer to an upload: the repository, the commit
// the upload became, how many files it kept, what it skipped (never
// null), and the names (never the values) of the settings in the .env
// files it skipped.
type UploadResult struct {
	Repo    string          `json:"repo"`
	Commit  string          `json:"commit"`
	Files   int             `json:"files"`
	Skipped []UploadSkipped `json:"skipped"`
	EnvKeys []string        `json:"env_keys,omitempty"`
	// Build is the newest build of the repository after the upload, in
	// sites.upload's answer: its commit tells whether it is the upload's.
	Build *AppBuild `json:"build,omitempty"`
	// Change is the change that puts the commit live (none when the site
	// held these files already), State where it stands and GoesLiveAt
	// when it goes live; Done is true once it is live, or at once when
	// nothing changed (no change). Callers read State, not Done, to tell
	// held from on its way.
	Change     int64       `json:"change,omitempty"`
	State      ChangeState `json:"state,omitempty"`
	StateWords string      `json:"state_words,omitempty"`
	GoesLiveAt time.Time   `json:"goes_live_at,omitzero"`
	Done       bool        `json:"done"`
}

// TemplateInstallStart is POST /api/templates/install: what
// templates.install takes, for the console. SourceRepo and SourceRef are
// for a template that takes the team's own repository; RequestedBy is the
// console member who asked.
type TemplateInstallStart struct {
	Template    string            `json:"template"`
	Name        string            `json:"name"`
	Inputs      map[string]string `json:"inputs,omitempty"`
	SourceRepo  string            `json:"source_repo,omitempty"`
	SourceRef   string            `json:"source_ref,omitempty"`
	RequestedBy string            `json:"requested_by,omitempty"`
}

// TemplateInstallStarted is the answer to a template install the console
// started: InstallID is the install's id (its app's id in the gateway),
// App its name, and Upload the commit its uploaded files became, if any.
type TemplateInstallStarted struct {
	InstallID string        `json:"install_id"`
	App       string        `json:"app"`
	Upload    *UploadResult `json:"upload,omitempty"`
}
