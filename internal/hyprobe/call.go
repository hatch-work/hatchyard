package hyprobe

// hy-probe call <url>: one HTTP request of an app's first-run setup
// (recipes' bootstrap steps), sent from inside the app's own container.
// The request comes as JSON on stdin, the answer goes as JSON to stdout,
// whatever its status: the engine decides what an answer means, so a 409
// is an answer here, not a failure. Exit 1 means no answer came.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
)

// MaxCallIn caps the request read from stdin.
const MaxCallIn = 1 << 20

// Call is the request on stdin.
type Call struct {
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
}

// Answer is what call writes to stdout: the status and at most MaxBody of
// the body.
type Answer struct {
	Status int    `json:"status"`
	Body   []byte `json:"body"`
}

var headerNameRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,64}$")

func call(env Env, rawURL string, in io.Reader, out io.Writer) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%q is not an http or https address", rawURL)
	}
	if in == nil {
		return fmt.Errorf("call reads its request on stdin")
	}
	raw, err := io.ReadAll(io.LimitReader(in, MaxCallIn+1))
	if err != nil {
		return err
	}
	if len(raw) > MaxCallIn {
		return fmt.Errorf("the request is over %d bytes", MaxCallIn)
	}
	var c Call
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("the request is not JSON: %v", err)
	}
	switch c.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return fmt.Errorf("%q is not a method call sends", c.Method)
	}
	req, err := http.NewRequest(c.Method, u.String(), bytes.NewReader(c.Body))
	if err != nil {
		return err
	}
	for k, v := range c.Headers {
		if !headerNameRe.MatchString(k) || bytes.ContainsAny([]byte(v), "\r\n") {
			return fmt.Errorf("%q is not a header call sends", k)
		}
		if http.CanonicalHeaderKey(k) == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "hy-probe")
	}
	cl := *env.Client
	cl.Timeout = RequestTimeout
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(Answer{Status: resp.StatusCode, Body: body})
}
