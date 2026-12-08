package recipes

import "slices"

// CredentialTypes is the registry of credential types a recipe may ask for
// (section 3.1 of the engine spec). A recipe names a type and the fields it
// reads; the vault supplies the values.
type CredentialTypes interface {
	// Fields returns the field names of typ, and false when typ is unknown.
	Fields(typ string) ([]string, bool)
}

// StaticTypes is a CredentialTypes held in a map: type -> field names.
type StaticTypes map[string][]string

// Fields implements CredentialTypes.
func (s StaticTypes) Fields(typ string) ([]string, bool) {
	f, ok := s[typ]
	return slices.Clone(f), ok
}

// BuiltinTypes are the credential types this release knows, until the type
// files of the recipe registry (task T13) replace them.
var BuiltinTypes = StaticTypes{
	"openai.api_key": {"key", "org"},
	"github.token":   {"token", "user"},
	"smtp":           {"host", "port", "username", "password", "from"},
	// A social network's developer app, which the person registers with
	// the network once so an app such as a scheduler can post for them.
	"social.x":         {"api_key", "api_secret"},
	"social.linkedin":  {"client_id", "client_secret"},
	"social.facebook":  {"app_id", "app_secret"},
	"social.instagram": {"app_id", "app_secret"},
	"social.threads":   {"app_id", "app_secret"},
	"social.youtube":   {"client_id", "client_secret"},
	"social.tiktok":    {"client_id", "client_secret"},
	"social.pinterest": {"client_id", "client_secret"},
	"social.reddit":    {"client_id", "client_secret"},
	"social.mastodon":  {"url", "client_id", "client_secret"},
}
