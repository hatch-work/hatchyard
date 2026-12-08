package recipes

// Wires: values one app of an app stack takes from another app of the
// same stack (section 8 of docs/specs/2026-12-04-hatchyard-templates.md).
// A wire names a place in the taking app (a field of a credential its
// recipe needs, a secret setting or a plain setting) and a value of the
// giving app: one of its bootstrap outputs (an API token), or its address
// inside the cluster. The rules of what may go where are here, so the
// template checker and the gateway apply the same ones.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Values a wire may take besides a bootstrap output: the giving app's
// address inside the cluster, on its main port (MainPort).
const (
	WireURL  = "url"  // http://<host>:<port>
	WireHost = "host" // <app>.app-<app>.svc
	WirePort = "port" // the main port's number
)

// WireConfig starts a wire's target that is a plain setting:
// "config.<name>". A secret setting is "settings.<name>" (SettingsNeed)
// and a credential field "<need>.<field>", as the gateway names them.
const WireConfig = "config"

// wireFits are the credential fields a bootstrap output may fill, as
// "<type>.<field>". Deny by default: an output fills no credential unless
// it is listed here. An app's admin login goes only to a recipe that
// explicitly needs an app.login.
var wireFits = map[string][]string{
	OutputAPIToken:      {"generic.api_key.value"},
	OutputAdminUsername: {"app.login.username"},
	OutputAdminPassword: {"app.login.password"},
}

// IsAddress reports whether a wire value is the giving app's address.
func IsAddress(value string) bool {
	return value == WireURL || value == WireHost || value == WirePort
}

// MainPort is the port other apps reach an app on: its first public port,
// or its first port when none is public.
func MainPort(r *Recipe) (Port, bool) {
	for _, p := range r.Run.Ports {
		if p.Public {
			return p, true
		}
	}
	if len(r.Run.Ports) > 0 {
		return r.Run.Ports[0], true
	}
	return Port{}, false
}

// ClusterHost is the name of app's Service inside the cluster.
func ClusterHost(app string) string { return app + ".app-" + app + ".svc" }

// WireAddress is the address value (url, host or port) of the app called
// app, from recipe r.
func WireAddress(app string, r *Recipe, value string) (string, error) {
	p, ok := MainPort(r)
	if !ok {
		return "", fmt.Errorf("%s listens on no port, so no other app can reach it", r.Name)
	}
	switch value {
	case WireHost:
		return ClusterHost(app), nil
	case WirePort:
		return strconv.Itoa(p.Port), nil
	case WireURL:
		return "http://" + ClusterHost(app) + ":" + strconv.Itoa(p.Port), nil
	}
	return "", fmt.Errorf("%s is not an address; use url, host or port", value)
}

// WireTarget is where a wire's value goes in the taking app, read from
// its name ("<need>.<field>", "settings.<name>" or "config.<name>").
type WireTarget struct {
	// Need and Field name a credential field; Need is SettingsNeed for a
	// secret setting.
	Need, Field string
	// Setting names a plain setting (config.<name>).
	Setting string
}

// String is the target's name, as the gateway keeps it.
func (t WireTarget) String() string {
	if t.Setting != "" {
		return WireConfig + "." + t.Setting
	}
	return t.Need + "." + t.Field
}

// ParseWireTarget reads a target's name against the taking app's recipe.
func ParseWireTarget(r *Recipe, name string) (WireTarget, error) {
	head, rest, ok := strings.Cut(name, ".")
	if !ok || head == "" || rest == "" || strings.Contains(rest, ".") {
		return WireTarget{}, fmt.Errorf("%q is not a place a value can go; write <need>.<field>, settings.<name> or config.<name>", name)
	}
	if head == WireConfig {
		if _, isNeed := r.need(WireConfig); isNeed {
			return WireTarget{}, fmt.Errorf("%s needs a credential called config, so config.%s is unclear", r.Name, rest)
		}
		return WireTarget{Setting: rest}, nil
	}
	return WireTarget{Need: head, Field: rest}, nil
}

// CheckWire checks one wire: the value value of the giving app (recipe
// src) going to target in the taking app (recipe dst). It says in plain
// words why it may not.
func CheckWire(src *Recipe, value string, dst *Recipe, target WireTarget) error {
	if src.Bootstrap != nil && src.Bootstrap.Manual {
		return fmt.Errorf("%s is set up by hand after it is installed, so no other app may take a value from it", src.Name)
	}
	address := IsAddress(value)
	if address {
		if _, ok := MainPort(src); !ok {
			return fmt.Errorf("%s listens on no port, so no other app can reach it", src.Name)
		}
	} else if !src.Bootstrap.Automatic() || src.Bootstrap.Outputs[value] == "" {
		outs := src.Bootstrap.OutputNames()
		if !src.Bootstrap.Automatic() {
			outs = nil
		}
		return fmt.Errorf("%s gives no %s; it gives %s", src.Name, value, strings.Join(append(outs, WireURL, WireHost, WirePort), ", "))
	}
	switch {
	case target.Setting != "":
		item, ok := dst.Config[target.Setting]
		if !ok {
			return fmt.Errorf("%s has no setting %s", dst.Name, target.Setting)
		}
		if item.Secret {
			return fmt.Errorf("%s is a secret setting of %s; write settings.%s", target.Setting, dst.Name, target.Setting)
		}
		if !address {
			return fmt.Errorf("%s is a plain setting of %s, shown on its page, so it takes only an address, never %s", target.Setting, dst.Name, value)
		}
		if item.Type != "" && item.Type != "string" {
			return fmt.Errorf("%s is a %s setting of %s; an address goes only to a string setting", target.Setting, item.Type, dst.Name)
		}
	case target.Need == SettingsNeed:
		item, ok := dst.Config[target.Field]
		if !ok || !item.Secret {
			return fmt.Errorf("%s has no secret setting %s", dst.Name, target.Field)
		}
		if value == OutputAdminUsername || value == OutputAdminPassword {
			return fmt.Errorf("%s's admin login goes only to an app that needs an app login (app.login), never to a setting", src.Name)
		}
	default:
		n, ok := dst.need(target.Need)
		if !ok {
			return fmt.Errorf("%s needs no credential called %s", dst.Name, target.Need)
		}
		if !slices.Contains(dst.CredentialFields()[target.Need], target.Field) {
			return fmt.Errorf("%s reads no field %s of its %s credential; it reads %s", dst.Name, target.Field, target.Need, strings.Join(dst.CredentialFields()[target.Need], ", "))
		}
		if address {
			if target.Field != value || n.Type == "app.login" {
				return fmt.Errorf("the %s of %s does not fit the %s field of a %s credential", value, src.Name, target.Field, n.Type)
			}
			break
		}
		if !slices.Contains(wireFits[value], n.Type+"."+target.Field) {
			return fmt.Errorf("%s's %s does not fit the %s field of a %s credential", src.Name, value, target.Field, n.Type)
		}
	}
	return nil
}

// CheckWireSet checks the wires of one taking app together: targets maps
// each target's name to the app it takes the value from. A credential is
// filled by wires whole or not at all, from one app: every field its
// recipe reads must be wired, from the same app.
func CheckWireSet(dst *Recipe, targets map[string]string) error {
	from := map[string]string{}
	got := map[string][]string{}
	for name, src := range targets {
		t, err := ParseWireTarget(dst, name)
		if err != nil {
			return err
		}
		if t.Setting != "" || t.Need == SettingsNeed {
			continue
		}
		if f, ok := from[t.Need]; ok && f != src {
			return fmt.Errorf("the %s credential of %s takes values from both %s and %s; take all of it from one app", t.Need, dst.Name, f, src)
		}
		from[t.Need] = src
		got[t.Need] = append(got[t.Need], t.Field)
	}
	fields := dst.CredentialFields()
	for need, have := range got {
		var missing []string
		for _, f := range fields[need] {
			if !slices.Contains(have, f) {
				missing = append(missing, f)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("the %s credential of %s is only partly wired: wire %s too, or none of it", need, dst.Name, strings.Join(missing, ", "))
		}
	}
	return nil
}

// WiredNeed reports whether the need as is filled by wires: at least one
// target names one of its fields (CheckWireSet makes that all of them).
func WiredNeed(targets []string, as string) bool {
	for _, t := range targets {
		if need, _, ok := strings.Cut(t, "."); ok && need == as {
			return true
		}
	}
	return false
}
