package recipes_test

import (
	"errors"
	"strings"
	"testing"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Uptime Kuma 2.5.13's answers (louislam/uptime-kuma:2.5.13-rootless at
// the recipe's digest, run in Docker and asked with curl), before and after
// its first admin was made over socket.io.
const (
	kumaOpen = `0{"sid":"hKFn3DEorhzhOIZeAAAA","upgrades":["websocket"],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`
	// After connecting, before the admin exists.
	kumaHelloSetup = "40{\"sid\":\"EHgodHw_TgixlaXGAAAA\"}\x1e42[\"info\",{\"primaryBaseURL\":null,\"serverTimezone\":\"UTC\",\"serverTimezoneOffset\":\"+00:00\"}]\x1e42[\"setup\"]\x1e42[\"loginRequired\"]"
	// After connecting, once the admin exists.
	kumaHelloDone = "40{\"sid\":\"CA2EIrITGeel3ePRAAAC\"}\x1e42[\"info\",{\"primaryBaseURL\":null,\"serverTimezone\":\"UTC\",\"serverTimezoneOffset\":\"+00:00\"}]\x1e42[\"loginRequired\"]"
	// Before a database is chosen, socket.io is not served: every path
	// answers the web page.
	kumaPage = "<!DOCTYPE html>\n<html lang=\"en\">\n<head>"
)

// kumaFake answers a socket.io check as Uptime Kuma 2.5.13 does. hello
// is what the first poll after connecting gets; polls queues the answers
// to later polls before the answer to the question.
type kumaFake struct {
	dbChosen bool
	hello    []string
	answer   string
	polls    []string

	connected, asked bool
	posts            []string
}

func (k *kumaFake) send(c recipes.SocketCall) (int, []byte, error) {
	if !k.dbChosen {
		return 200, []byte(kumaPage), nil
	}
	if !strings.HasPrefix(c.Path, "/socket.io/?EIO=4&transport=polling") {
		return 404, nil, nil
	}
	if !strings.Contains(c.Path, "&sid=") {
		return 200, []byte(kumaOpen), nil
	}
	if !strings.HasSuffix(c.Path, "&sid=hKFn3DEorhzhOIZeAAAA") {
		return 400, []byte(`{"code":1,"message":"Session ID unknown"}`), nil
	}
	if c.Method == "POST" {
		p := string(c.Body)
		k.posts = append(k.posts, p)
		switch p {
		case "40":
			k.connected = true
		case `421["needSetup"]`:
			k.asked = true
		}
		return 200, []byte("ok"), nil
	}
	switch {
	case !k.connected:
		return 200, []byte("2"), nil
	case len(k.hello) > 0:
		h := k.hello[0]
		k.hello = k.hello[1:]
		return 200, []byte(h), nil
	case !k.asked:
		return 200, []byte("2"), nil
	case len(k.polls) > 0:
		p := k.polls[0]
		k.polls = k.polls[1:]
		return 200, []byte(p), nil
	case k.answer != "":
		return 200, []byte(k.answer), nil
	}
	return 200, []byte("2"), nil
}

func kumaCheck(t *testing.T) *recipes.SocketIOCheck {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	c := all["uptime-kuma"].Bootstrap.SetupCheck
	if c == nil || c.SocketIO == nil {
		t.Fatal("uptime-kuma has no socket.io setup check")
	}
	return c.SocketIO
}

// The shipped Uptime Kuma check, against its recorded answers.
func TestUptimeKumaSetupCheck(t *testing.T) {
	c := kumaCheck(t)
	cases := []struct {
		name string
		app  *kumaFake
		done bool
		err  bool
	}{
		{"no database chosen", &kumaFake{}, false, true},
		{"no admin yet", &kumaFake{dbChosen: true, hello: []string{kumaHelloSetup}, answer: "431[true]"}, false, false},
		{"admin made", &kumaFake{dbChosen: true, hello: []string{kumaHelloDone}, answer: "431[false]"}, true, false},
	}
	for _, tc := range cases {
		done, err := c.SetupDone(tc.app.send)
		if done != tc.done || (err != nil) != tc.err {
			t.Errorf("%s: done %v (%v)", tc.name, done, err)
		}
		if tc.app.dbChosen && tc.app.posts[len(tc.app.posts)-1] != "1" {
			t.Errorf("%s: the session was not closed: %q", tc.name, tc.app.posts)
		}
	}
	// /api/entry-page answers the same before and after the admin exists,
	// so the check must not read it.
	if c := kumaCheck(t); c.Ask != "needSetup" || c.After != "info" || c.Done != "false" {
		t.Fatalf("%+v", c)
	}
}

// Whatever the app answers, only the exact answer means done.
func TestSocketIOCheckFailsClosed(t *testing.T) {
	c := &recipes.SocketIOCheck{After: "info", Ask: "needSetup", Done: "false"}
	cases := []struct {
		name string
		app  *kumaFake
		done bool
		err  string
	}{
		{"another value", &kumaFake{dbChosen: true, hello: []string{kumaHelloDone}, answer: `431["false"]`}, false, ""},
		{"null", &kumaFake{dbChosen: true, hello: []string{kumaHelloDone}, answer: `431[null]`}, false, ""},
		{"empty answer", &kumaFake{dbChosen: true, hello: []string{kumaHelloDone}, answer: `431[]`}, false, "not a socket.io answer"},
		{"answer to another question", &kumaFake{dbChosen: true, hello: []string{kumaHelloDone}, answer: `432[false]`}, false, "no answer came"},
		{"no answer", &kumaFake{dbChosen: true, hello: []string{kumaHelloDone}}, false, "no answer came"},
		{"no info", &kumaFake{dbChosen: true, hello: []string{`40{"sid":"x"}`}, answer: "431[false]"}, false, "no answer came"},
		{"connection refused", &kumaFake{dbChosen: true, hello: []string{`44{"message":"Not authorized"}`}, answer: "431[false]"}, false, "refused"},
		{"session closed", &kumaFake{dbChosen: true, hello: []string{"1"}, answer: "431[false]"}, false, "closed"},
		{"not socket.io", &kumaFake{}, false, "does not answer as socket.io"},
	}
	for _, tc := range cases {
		done, err := c.SetupDone(tc.app.send)
		if done != tc.done || (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: done %v (%v)", tc.name, done, err)
		}
	}
	// A session id that is not one is not used in a path.
	bad := func(c recipes.SocketCall) (int, []byte, error) {
		return 200, []byte(`0{"sid":"a&b=c"}`), nil
	}
	if done, err := c.SetupDone(bad); done || err == nil {
		t.Fatalf("odd sid: %v %v", done, err)
	}
	// An error sending is an error, never done.
	fail := func(c recipes.SocketCall) (int, []byte, error) { return 0, nil, errors.New("unreachable") }
	if done, err := c.SetupDone(fail); done || err == nil {
		t.Fatalf("unreachable: %v %v", done, err)
	}
}

// Packets may come over several polls, with pings between: the check
// answers each ping and waits.
func TestSocketIOCheckWaits(t *testing.T) {
	c := &recipes.SocketIOCheck{After: "info", Ask: "needSetup", Done: "false"}
	app := &kumaFake{
		dbChosen: true,
		hello:    []string{`40{"sid":"x"}`, "2", "42[\"info\",{}]\x1e42[\"loginRequired\"]"},
		polls:    []string{"2"},
		answer:   "431[false]",
	}
	done, err := c.SetupDone(app.send)
	if !done || err != nil {
		t.Fatalf("done %v (%v)", done, err)
	}
	pongs := 0
	for _, p := range app.posts {
		if p == "3" {
			pongs++
		}
	}
	if pongs != 2 {
		t.Fatalf("pongs %d in %q", pongs, app.posts)
	}
	// With no after, it asks once connected.
	app = &kumaFake{dbChosen: true, hello: []string{`40{"sid":"x"}`}, answer: "431[false]"}
	if done, err := (&recipes.SocketIOCheck{Ask: "needSetup", Done: "false"}).SetupDone(app.send); !done || err != nil {
		t.Fatalf("no after: %v %v", done, err)
	}
}

func TestSocketIOCheckRules(t *testing.T) {
	text := base + "bootstrap:\n  manual: true\n  port: http\n  setup_check:\n    socketio: { after: info, ask: needSetup, done: \"false\" }\n"
	r, vs := parse(t, text)
	if vs != nil {
		t.Fatal(vs)
	}
	c := r.Bootstrap.SetupCheck
	if c.SocketIO == nil || c.SocketIO.Ask != "needSetup" {
		t.Fatalf("%+v", c)
	}
	// Never read as a JSON answer, which would hold with no condition.
	if done, err := c.SetupDone(200, []byte(`{}`)); done || err == nil {
		t.Fatal("a socket.io check read as a JSON answer")
	}
	for _, bad := range []string{
		strings.Replace(text, "ask: needSetup", "ask: \"need setup\"", 1),
		strings.Replace(text, "ask: needSetup, ", "", 1),
		strings.Replace(text, "after: info", "after: \"1x\"", 1),
		strings.Replace(text, `done: "false"`, `done: "fals"`, 1),
		strings.Replace(text, `, done: "false"`, "", 1),
		strings.Replace(text, "socketio: {", "socketio: { path: \"/socket.io/?x=1\",", 1),
		strings.Replace(text, "socketio: {", "socketio: { path: \"/a/../b\",", 1),
		strings.Replace(text, "    socketio:", "    path: /api/x\n    socketio:", 1),
		strings.Replace(text, "port: http", "port: web", 1),
	} {
		if _, vs := parse(t, bad); vs == nil {
			t.Errorf("passed:\n%s", bad)
		}
	}
}
