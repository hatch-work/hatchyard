package model

// Environment: the settings and secrets of a built component (design: site
// environment). The gateway keeps every version sealed and writes the
// component's <component>-vars Secret; the console and the MCP tools read
// and change it through /api/apps/{id}/env. Every limit and word list both
// sides check lives here, once.

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// EnvNamePattern is a variable's name, as POSIX names one: letters,
	// digits and _, not starting with a digit, at most EnvMaxNameLen
	// characters. Lower case is allowed: some names are read in lower case
	// (http_proxy, no_proxy).
	EnvNamePattern = `^[A-Za-z_][A-Za-z0-9_]{0,127}$`
	// EnvMaxNameLen is the longest name EnvNamePattern takes.
	EnvMaxNameLen = 128
	// EnvMaxVars is the most variables one component may have.
	EnvMaxVars = 200
	// EnvMaxValueBytes is the largest value; EnvMaxSetBytes the largest
	// set of names and values together.
	EnvMaxValueBytes = 32 << 10
	EnvMaxSetBytes   = 256 << 10
	// EnvKeepVersions is how many versions a component keeps.
	EnvKeepVersions = 50
	// EnvCheckInterval is how often the agent checks each component's
	// Secret against its saved version.
	EnvCheckInterval = 5 * time.Minute
	// TeamSettingAISecretValues lets AI tools set secret values; off by
	// default (TeamSettingDefaults).
	TeamSettingAISecretValues = "ai_secret_values"
)

// The states of an environment (AppEnv.State).
const (
	EnvStateOK      = "ok"
	EnvStateWriting = "writing"
	EnvStateNotRead = "not_read"
	EnvStateProblem = "problem"
)

// TeamSettingDefaults is every team setting and its value until the
// console sends one: the deny side of each.
var TeamSettingDefaults = map[string]bool{
	TeamSettingAISecretValues: false,
}

// EnvReservedNames and EnvReservedPrefixes are the names no component's
// variables may take, whatever its plan wires (AppEnv.Reserved adds those),
// in any case: path is refused as PATH is, so no name passes for one
// Hatchyard sets.
var (
	EnvReservedNames    = []string{"PATH", "HOME", "HOSTNAME"}
	EnvReservedPrefixes = []string{"KUBERNETES_", "HATCHYARD_"}
)

// SecretKeyWords are the words in a name that make its value secret by
// default (IsSecretName), and that the audit redacts.
var SecretKeyWords = []string{"token", "secret", "password", "passwd", "authorization", "cookie", "key", "apikey", "auth", "credential", "credentials", "secrets", "dsn", "private"}

// envNameRE is EnvNamePattern compiled.
var envNameRE = regexp.MustCompile(EnvNamePattern)

// envNameSeparators split a name into the parts IsSecretName looks at.
const envNameSeparators = "_-."

// IsSecretName says whether a variable called name is secret by default:
// one of its parts, split on _ - and ., is one of SecretKeyWords, case
// aside. Only whole parts count: PUBLIC_KEYBOARD is not secret.
func IsSecretName(name string) bool {
	for _, p := range strings.FieldsFunc(name, func(r rune) bool { return strings.ContainsRune(envNameSeparators, r) }) {
		if slices.Contains(SecretKeyWords, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// EnvShownName is name as a sentence shows it: at most EnvShownNameLen
// characters, then "…".
func EnvShownName(name string) string {
	if r := []rune(name); len(r) > EnvShownNameLen {
		return string(r[:EnvShownNameLen]) + "…"
	}
	return name
}

// EnvShownNameLen is how much of a name a sentence shows before "…".
const EnvShownNameLen = 40

// EnvNameTexts are EnvNameProblem's sentences by kind, with {name} (the
// name as shown), {max} (EnvMaxNameLen) and {prefix} (the reserved
// prefix) to fill in. A page's script that
// checks names before a save uses these same sentences.
var EnvNameTexts = map[string]string{
	"empty":    "Give each variable a name.",
	"long":     "{name} is too long: a name has at most {max} characters.",
	"bad":      "{name} can't be a name. Names use letters, digits and _, and don't start with a digit.",
	"reserved": "{name} is set by Hatchyard for this app, so it can't be set here.",
	"prefix":   "{name} starts with {prefix}, which Hatchyard keeps for itself.",
}

// envNameText is the sentence of kind for name.
func envNameText(kind, name, prefix string) string {
	return strings.NewReplacer("{name}", EnvShownName(name), "{max}", strconv.Itoa(EnvMaxNameLen),
		"{prefix}", prefix).Replace(EnvNameTexts[kind])
}

// EnvNameProblem is why name can't be a variable of a component whose plan
// reserves the names in reserved, as a plain sentence naming it, or "" when
// it can. EnvReservedNames and EnvReservedPrefixes always count.
func EnvNameProblem(name string, reserved []string) string {
	switch {
	case name == "":
		return envNameText("empty", name, "")
	case len(name) > EnvMaxNameLen:
		return envNameText("long", name, "")
	case !envNameRE.MatchString(name):
		return envNameText("bad", name, "")
	case slices.ContainsFunc(EnvReservedNames, sameName(name)) || slices.ContainsFunc(reserved, sameName(name)):
		return envNameText("reserved", name, "")
	}
	for _, p := range EnvReservedPrefixes {
		if len(name) >= len(p) && strings.EqualFold(name[:len(p)], p) {
			return envNameText("prefix", name, p)
		}
	}
	return ""
}

// sameName matches a name equal to name, case aside.
func sameName(name string) func(string) bool {
	return func(n string) bool { return strings.EqualFold(n, name) }
}

// EnvVar is one variable as read: a plain one with its value, a secret one
// never with its value. HasValue false is a secret named with no value yet
// ("Needs a value").
type EnvVar struct {
	Name     string    `json:"name"`
	Secret   bool      `json:"secret"`
	Value    string    `json:"value,omitempty"` // plain only
	HasValue bool      `json:"has_value"`
	SetAt    time.Time `json:"set_at"`
	SetBy    string    `json:"set_by"`
}

// AppEnv is one component's environment: its variables, the names its plan
// reserves (the complete list, EnvReservedNames included), and where it
// stands: saved, written to its Secret, used by the last restart, and
// whether the deploy file reads it.
type AppEnv struct {
	App          string   `json:"app"`
	Component    string   `json:"component"`
	Vars         []EnvVar `json:"vars"`
	Reserved     []string `json:"reserved"`
	SavedVersion int      `json:"saved_version"`
	// ReleasedVersion is the version a change put live, the one written
	// next; a newer saved version waits for Change.
	ReleasedVersion  int           `json:"released_version"`
	WrittenVersion   int           `json:"written_version"`
	RestartedVersion int           `json:"restarted_version"`
	ReadOK           bool          `json:"read_ok"`
	State            string        `json:"state"` // EnvState*
	Problem          string        `json:"problem,omitempty"`
	Change           *ChangeAnswer `json:"change,omitempty"`
	// Waiting, on a save that went live at once, says a change to the
	// settings still waits for approval and the save doesn't include it.
	Waiting string `json:"waiting,omitempty"`
	// WaitingChange is the number of the change Waiting names.
	WaitingChange int64 `json:"waiting_change,omitempty"`
}

// EnvWaitingWords is AppEnv.Waiting for change n.
func EnvWaitingWords(n int64) string {
	return fmt.Sprintf("A change to these settings is waiting for approval (#%d); this save doesn't include it.", n)
}

// EnvChange is one variable in a save: a new value, and whether it is
// secret. A secret with no Value keeps its old one; turning a secret plain
// needs a Value.
type EnvChange struct {
	Value  *string `json:"value,omitempty"`
	Secret *bool   `json:"secret,omitempty"`
}

// EnvPatch is one save against BaseVersion, the version it was made from:
// another save since is refused as stale.
type EnvPatch struct {
	BaseVersion int                  `json:"base_version"`
	Set         map[string]EnvChange `json:"set,omitempty"`
	Remove      []string             `json:"remove,omitempty"`
	Note        string               `json:"note,omitempty"`
	RequestedBy string               `json:"requested_by,omitempty"`
}

// EnvVersion is one saved version in the history: who, when, and which
// names it added, changed and removed; never a value.
type EnvVersion struct {
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy string    `json:"created_by"`
	Note      string    `json:"note,omitempty"`
	Added     []string  `json:"added,omitempty"`
	Changed   []string  `json:"changed,omitempty"`
	Removed   []string  `json:"removed,omitempty"`
}

// TeamSettings is the team's settings the console sends each of its
// servers (PUT /api/team-settings), whole: Version only goes up, and
// ContentHash is the console's hash of Settings.
type TeamSettings struct {
	Version     int             `json:"version"`
	ContentHash string          `json:"content_hash"`
	Settings    map[string]bool `json:"settings"`
}
