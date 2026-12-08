package recipes

import (
	"strings"
	"testing"
)

func wireGiver() *Recipe {
	return &Recipe{Name: "giver",
		Run: Run{Ports: []Port{{Name: "admin", Port: 9000}, {Name: "http", Port: 8080, Public: true}}},
		Bootstrap: &Bootstrap{Port: "http", Steps: []BootStep{{Method: "POST", Path: "/setup"}},
			Outputs: map[string]string{OutputAdminUsername: "admin", OutputAdminPassword: "${boot.pw}", OutputAPIToken: "${boot.key}", "webhook_secret": "${boot.hook}"}}}
}

func wireTaker() *Recipe {
	return &Recipe{Name: "taker",
		Config: map[string]ConfigItem{
			"api_base": {Type: "string"},
			"workers":  {Type: "int"},
			"hook_key": {Type: "string", Secret: true},
		},
		ConfigOrder: []string{"api_base", "workers", "hook_key"},
		Needs: []Need{
			{Type: "generic.api_key", As: "giver", Env: map[string]string{"GIVER_KEY": "value"}},
			{Type: "app.login", As: "login", Optional: true, Env: map[string]string{"U": "username", "P": "password"}},
			{Type: "smtp", As: "mail", Optional: true, Env: map[string]string{"H": "host", "PORT": "port"}},
		}}
}

func TestCheckWire(t *testing.T) {
	src, dst := wireGiver(), wireTaker()
	manual := wireGiver()
	manual.Bootstrap = &Bootstrap{Manual: true, Port: "http"}
	plain := wireGiver()
	plain.Bootstrap = nil
	cases := []struct {
		src    *Recipe
		value  string
		target string
		bad    string
	}{
		{src, OutputAPIToken, "giver.value", ""},
		{src, WireURL, "config.api_base", ""},
		{src, "webhook_secret", "settings.hook_key", ""},
		{src, OutputAPIToken, "settings.hook_key", ""},
		{src, WireHost, "mail.host", ""},
		{src, WirePort, "mail.port", ""},
		{src, OutputAdminUsername, "login.username", ""},
		{src, OutputAdminPassword, "login.password", ""},
		{plain, WireURL, "config.api_base", ""},
		{manual, WireURL, "config.api_base", "set up by hand"},
		{plain, OutputAPIToken, "giver.value", "gives no api_token"},
		{src, "nothing", "giver.value", "gives no nothing"},
		{src, OutputAPIToken, "config.api_base", "takes only an address"},
		{src, WireURL, "config.workers", "int setting"},
		{src, WireURL, "config.hook_key", "secret setting"},
		{src, WireURL, "config.nope", "no setting nope"},
		{src, OutputAdminPassword, "settings.hook_key", "admin login goes only"},
		{src, OutputAdminPassword, "giver.value", "does not fit"},
		{src, OutputAPIToken, "login.password", "does not fit"},
		{src, WireHost, "mail.port", "does not fit"},
		{src, WireURL, "giver.value", "does not fit"},
		{src, OutputAPIToken, "nope.value", "no credential called nope"},
		{src, OutputAPIToken, "giver.key", "reads no field key"},
		{src, OutputAPIToken, "settings.api_base", "no secret setting"},
	}
	for _, c := range cases {
		tg, err := ParseWireTarget(dst, c.target)
		if err == nil {
			err = CheckWire(c.src, c.value, dst, tg)
		}
		switch {
		case c.bad == "" && err != nil:
			t.Errorf("%s -> %s: %v", c.value, c.target, err)
		case c.bad != "" && (err == nil || !strings.Contains(err.Error(), c.bad)):
			t.Errorf("%s -> %s: want %q, got %v", c.value, c.target, c.bad, err)
		}
		if err == nil && tg.String() != c.target {
			t.Errorf("%s reads back as %s", c.target, tg)
		}
	}
	for _, bad := range []string{"value", "a.b.c", ".x", "x."} {
		if _, err := ParseWireTarget(dst, bad); err == nil {
			t.Errorf("%q read as a target", bad)
		}
	}
}

func TestCheckWireSet(t *testing.T) {
	dst := wireTaker()
	if err := CheckWireSet(dst, map[string]string{"mail.host": "a", "mail.port": "a", "giver.value": "b", "config.api_base": "c", "settings.hook_key": "d"}); err != nil {
		t.Fatal(err)
	}
	if err := CheckWireSet(dst, map[string]string{"mail.host": "a"}); err == nil || !strings.Contains(err.Error(), "wire port too") {
		t.Fatalf("partial: %v", err)
	}
	if err := CheckWireSet(dst, map[string]string{"mail.host": "a", "mail.port": "b"}); err == nil || !strings.Contains(err.Error(), "from one app") {
		t.Fatalf("two sources: %v", err)
	}
	if !WiredNeed([]string{"mail.host", "config.x"}, "mail") || WiredNeed([]string{"mail.host"}, "giver") {
		t.Fatal("WiredNeed")
	}
}

func TestWireAddress(t *testing.T) {
	src := wireGiver()
	for v, want := range map[string]string{WireURL: "http://kit-api.app-kit-api.svc:8080", WireHost: "kit-api.app-kit-api.svc", WirePort: "8080"} {
		if got, err := WireAddress("kit-api", src, v); err != nil || got != want {
			t.Errorf("%s: %q %v", v, got, err)
		}
	}
	src.Run.Ports[1].Public = false
	if p, _ := MainPort(src); p.Port != 9000 {
		t.Errorf("no public port: main port %d, want the first", p.Port)
	}
	src.Run.Ports = nil
	if _, err := WireAddress("kit-api", src, WireURL); err == nil {
		t.Error("an app with no port has an address")
	}
}
