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
}
