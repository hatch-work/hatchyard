package recipes

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// Limits on what an install may pass in, checked before anything is stored.
const (
	MaxConfigEntries = 50
	MaxConfigValue   = 2048
)

// CheckInputs checks what a person (or an AI) asks for at install, before
// the app is stored: the size exists, every config key is declared and
// every value fits its type. Resolve checks the same again on the box.
func CheckInputs(r *Recipe, size string, config map[string]string) error {
	if _, ok := r.Sizes[size]; !ok {
		return fmt.Errorf("%s has no size %q; it has %s", r.Name, size, strings.Join(r.sizeList(), ", "))
	}
	if len(config) > MaxConfigEntries {
		return fmt.Errorf("at most %d settings may be given", MaxConfigEntries)
	}
	for _, k := range sortedKeys(config) {
		c, ok := r.Config[k]
		if !ok {
			known := "none"
			if len(r.ConfigOrder) > 0 {
				known = strings.Join(r.ConfigOrder, ", ")
			}
			return fmt.Errorf("%s has no setting %q; its settings: %s", r.Name, k, known)
		}
		if c.Secret {
			return fmt.Errorf("setting %s is secret, so it is never sent with the plain settings: send it as the secret setting %s.%s (in the secrets of apps.install, or with apps.set_secret)", k, SettingsNeed, k)
		}
		v := config[k]
		if len(v) > MaxConfigValue {
			return fmt.Errorf("setting %s is longer than %d characters", k, MaxConfigValue)
		}
		if err := checkValue(c, v); err != nil {
			return fmt.Errorf("setting %s: %v", k, err)
		}
	}
	return nil
}

// CheckSetting checks the value of a secret setting. Its error never
// quotes the value.
func CheckSetting(r *Recipe, name, value string) error {
	c, ok := r.Config[name]
	if !ok || !c.Secret {
		return fmt.Errorf("%s has no secret setting %q", r.Name, name)
	}
	if value == "" || len(value) > MaxConfigValue {
		return fmt.Errorf("setting %s must be 1 to %d characters", name, MaxConfigValue)
	}
	if err := checkValue(c, value); err != nil {
		return fmt.Errorf("setting %s does not fit its rules", name)
	}
	return nil
}

// RequiredCredentialFields lists, for each credential the recipe needs and
// cannot do without, the fields it reads: need as -> fields.
func (r *Recipe) RequiredCredentialFields() map[string][]string {
	out := map[string][]string{}
	for _, n := range r.Needs {
		if !n.Optional {
			out[n.As] = needFields(n)
		}
	}
	if s := r.SecretSettings(); len(s) > 0 {
		out[SettingsNeed] = s
	}
	return out
}

// CredentialFields lists the fields every need reads, optional or not.
func (r *Recipe) CredentialFields() map[string][]string {
	out := map[string][]string{}
	for _, n := range r.Needs {
		out[n.As] = needFields(n)
	}
	if s := r.SecretSettings(); len(s) > 0 {
		out[SettingsNeed] = s
	}
	return out
}

// Digest is the hex SHA-256 of the recipe file of name in fsys (a recipes
// catalog such as the embedded one) and of every recipe it requires, down
// the whole chain, so a gateway and an agent can tell they would install
// the same thing, dependencies included. Each file goes in as its name,
// its length and its bytes, in name order.
func Digest(fsys fs.FS, name string) (string, error) {
	files := map[string][]byte{}
	var walk func(n string, depth int) error
	walk = func(n string, depth int) error {
		if _, ok := files[n]; ok {
			return nil
		}
		if !dnsLabelRe.MatchString(n) {
			return fmt.Errorf("%q is not a recipe name", n)
		}
		if depth > 8 {
			return fmt.Errorf("%s requires recipes too deep", name)
		}
		data, err := fs.ReadFile(fsys, path.Join(n, FileName))
		if err != nil {
			return fmt.Errorf("there is no recipe named %s", n)
		}
		files[n] = data
		var head struct {
			Requires []struct {
				Recipe string `yaml:"recipe"`
			} `yaml:"requires"`
		}
		if err := yaml.Unmarshal(data, &head); err != nil {
			return fmt.Errorf("recipe %s is not valid YAML", n)
		}
		for _, q := range head.Requires {
			if err := walk(q.Recipe, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(name, 0); err != nil {
		return "", err
	}
	h := sha256.New()
	for _, n := range sortedKeys(files) {
		fmt.Fprintf(h, "%d:%s\n%d\n", len(n), n, len(files[n]))
		h.Write(files[n])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
