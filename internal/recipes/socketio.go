package recipes

// A setup check over socket.io, for an app that tells whether its setup
// is done only there.
//
// Uptime Kuma is one: no plain HTTP answer of it differs before and after
// its first admin exists (checked at 2.5.13), but a socket.io client that
// sends the event needSetup gets the answer true or false. The check speaks
// the smallest part of socket.io that asks this: Engine.IO version 4 over
// HTTP long-polling, each request a plain GET or POST, so it goes the same
// way as every other request to an app (Cluster.AppRequest). It opens a
// session, connects to the main namespace, waits for the event that says
// the app listens (after), sends the event ask with an acknowledgement id,
// and reads the acknowledgement. The setup is done only when the answer's
// first value is exactly done. Anything else (another value, no answer, an
// error, a page that is not socket.io) means not done: the check fails
// closed.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// SocketIOCheck asks a socket.io app whether its setup is done.
type SocketIOCheck struct {
	// Path is where the app serves socket.io; empty means /socket.io/.
	Path string `yaml:"path"`
	// After is the event the app sends once it listens for Ask; empty
	// means the check asks as soon as it is connected.
	After string `yaml:"after"`
	// Ask is the event sent; the app answers it.
	Ask string `yaml:"ask"`
	// Done is the answer that means the setup is done, as JSON: false,
	// true, "done", 0.
	Done string `yaml:"done"`
}

// DefaultSocketIOPath is where socket.io is served unless a check says.
const DefaultSocketIOPath = "/socket.io/"

// Limits of a socket.io check.
const (
	// socketPolls is how many long-polls one wait may take. A poll the
	// app has nothing for ends with its ping, every 25 s by default.
	socketPolls = 4
	// socketAckID is the acknowledgement id of the one question asked.
	socketAckID = "1"
)

var (
	socketEvent = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,63}$`)
	socketSID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// SocketCall is one HTTP request of a socket.io check.
type SocketCall struct {
	Method string
	Path   string
	Body   []byte
}

// SocketSend sends one request of a socket.io check and returns the
// status and body of the answer.
type SocketSend func(SocketCall) (status int, body []byte, err error)

// path is the check's socket.io path.
func (s *SocketIOCheck) path() string {
	if s.Path == "" {
		return DefaultSocketIOPath
	}
	return s.Path
}

// validate returns what is wrong with the check, if anything.
func (s *SocketIOCheck) validate() []string {
	var bad []string
	if strings.Contains(s.Path, "?") {
		bad = append(bad, "path takes no query: the check adds its own")
	}
	if !socketEvent.MatchString(s.Ask) {
		bad = append(bad, fmt.Sprintf("ask %q must be an event name: a letter, then letters, digits, _ . : or -", s.Ask))
	}
	if s.After != "" && !socketEvent.MatchString(s.After) {
		bad = append(bad, fmt.Sprintf("after %q must be an event name: a letter, then letters, digits, _ . : or -", s.After))
	}
	if _, err := compactJSON([]byte(s.Done)); s.Done == "" || err != nil {
		bad = append(bad, fmt.Sprintf("done %q must be the JSON value that means the setup is done, like false or \"done\"", s.Done))
	}
	return bad
}

// compactJSON is v as compact JSON, or an error when it is not one JSON value.
func compactJSON(v []byte) (string, error) {
	var b bytes.Buffer
	if err := json.Compact(&b, v); err != nil {
		return "", err
	}
	var x any
	if err := json.Unmarshal(b.Bytes(), &x); err != nil {
		return "", err
	}
	return b.String(), nil
}

// SetupDone runs the check with send and says whether the setup is done.
// An error means it could not tell, which the caller must take as not done.
func (s *SocketIOCheck) SetupDone(send SocketSend) (bool, error) {
	want, err := compactJSON([]byte(s.Done))
	if err != nil {
		return false, fmt.Errorf("the setup check's done value is not JSON")
	}
	base := s.path() + "?EIO=4&transport=polling"

	// Open a session.
	st, body, err := send(SocketCall{Method: "GET", Path: base})
	if err != nil {
		return false, err
	}
	if st != 200 || len(body) == 0 || body[0] != '0' {
		return false, fmt.Errorf("the app does not answer as socket.io at %s yet (status %d)", s.path(), st)
	}
	var open struct {
		SID string `json:"sid"`
	}
	if err := json.Unmarshal(body[1:], &open); err != nil || !socketSID.MatchString(open.SID) {
		return false, fmt.Errorf("the app's socket.io answer has no session id")
	}
	sess := base + "&sid=" + open.SID
	c := &socketSession{send: send, path: sess}
	defer c.close()

	// Connect to the main namespace.
	if err := c.post("40"); err != nil {
		return false, err
	}
	connected := false
	ready := func(p string) (bool, error) {
		switch {
		case strings.HasPrefix(p, "40"):
			connected = true
		case strings.HasPrefix(p, "44"):
			return false, fmt.Errorf("the app refused the socket.io connection")
		case strings.HasPrefix(p, "42") && connected && s.After != "":
			name, err := eventName(p[2:])
			if err == nil && name == s.After {
				return true, nil
			}
		}
		return connected && s.After == "", nil
	}
	if err := c.until(ready); err != nil {
		return false, fmt.Errorf("waiting for the app over socket.io: %w", err)
	}

	// Ask, and read the answer.
	ask, _ := json.Marshal([]string{s.Ask})
	if err := c.post("42" + socketAckID + string(ask)); err != nil {
		return false, err
	}
	var answer string
	got := func(p string) (bool, error) {
		rest, ok := strings.CutPrefix(p, "43"+socketAckID)
		if !ok || !strings.HasPrefix(rest, "[") {
			return false, nil
		}
		var args []json.RawMessage
		if err := json.Unmarshal([]byte(rest), &args); err != nil || len(args) == 0 {
			return false, fmt.Errorf("the app's answer to %s is not a socket.io answer", s.Ask)
		}
		a, err := compactJSON(args[0])
		answer = a
		return err == nil, err
	}
	if err := c.until(got); err != nil {
		return false, fmt.Errorf("asking the app %s over socket.io: %w", s.Ask, err)
	}
	return answer == want, nil
}

// eventName is a socket.io event's name, from the packet's data.
func eventName(data string) (string, error) {
	var args []json.RawMessage
	if err := json.Unmarshal([]byte(data), &args); err != nil || len(args) == 0 {
		return "", errors.New("not an event")
	}
	var name string
	if err := json.Unmarshal(args[0], &name); err != nil {
		return "", errors.New("not an event")
	}
	return name, nil
}

// socketSession is one Engine.IO polling session.
type socketSession struct {
	send SocketSend
	path string
}

// post sends one packet.
func (c *socketSession) post(packet string) error {
	st, body, err := c.send(SocketCall{Method: "POST", Path: c.path, Body: []byte(packet)})
	if err != nil {
		return err
	}
	if st != 200 || string(body) != "ok" {
		return fmt.Errorf("the app's socket.io session did not take a message (status %d)", st)
	}
	return nil
}

// until long-polls until stop says so, answering pings. stop sees each
// message packet whole: 4 then the socket.io packet, like 42["info"].
func (c *socketSession) until(stop func(packet string) (bool, error)) error {
	for range socketPolls {
		st, body, err := c.send(SocketCall{Method: "GET", Path: c.path})
		if err != nil {
			return err
		}
		if st != 200 {
			return fmt.Errorf("the app's socket.io session answered with status %d", st)
		}
		// Engine.IO 4 joins packets with the record separator.
		for _, p := range strings.Split(string(body), "\x1e") {
			switch {
			case p == "1":
				return errors.New("the app closed the socket.io session")
			case p == "2":
				if err := c.post("3"); err != nil {
					return err
				}
			case strings.HasPrefix(p, "4"):
				done, err := stop(p)
				if err != nil || done {
					return err
				}
			}
		}
	}
	return errors.New("no answer came")
}

// close ends the session; its answer does not matter.
func (c *socketSession) close() {
	_, _, _ = c.send(SocketCall{Method: "POST", Path: c.path, Body: []byte("1")})
}
