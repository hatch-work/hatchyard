package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// envAPI calls the environment routes as the console's client does
// (client/env.go, which this package cannot import), so the tests go
// through the same requests. Its errors never fail a test by themselves,
// so it may run on another goroutine.
type envAPI struct{ url, key string }

func (h envHarness) api(key string) envAPI { return envAPI{url: h.srv.URL, key: key} }

// envAPIError is a refusal: the status, the sentence, and with a stale
// save the version there is.
type envAPIError struct {
	status int
	msg    string
	have   *int
}

func (e *envAPIError) Error() string { return fmt.Sprintf("%d: %s", e.status, e.msg) }

func staleHave(err error) (int, bool) {
	var e *envAPIError
	if errors.As(err, &e) && e.status == http.StatusConflict && e.msg == "stale" && e.have != nil {
		return *e.have, true
	}
	return 0, false
}

func envStatus(err error) int {
	var e *envAPIError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

func (c envAPI) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.url+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
			Have  *int   `json:"have"`
		}
		_ = json.Unmarshal(raw, &e)
		return &envAPIError{status: resp.StatusCode, msg: e.Error, have: e.Have}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func envAPIPath(app, component, rest string) string {
	return "/api/apps/" + url.PathEscape(app) + "/env" + rest + "?component=" + url.QueryEscape(component)
}

func (c envAPI) AppEnv(_ context.Context, app, component string) (AppEnv, error) {
	var out AppEnv
	return out, c.call(http.MethodGet, envAPIPath(app, component, ""), nil, &out)
}

func (c envAPI) PatchAppEnv(_ context.Context, app, component string, p EnvPatch) (AppEnv, error) {
	var out AppEnv
	return out, c.call(http.MethodPatch, envAPIPath(app, component, ""), p, &out)
}

func (c envAPI) AppEnvVersions(_ context.Context, app, component string) ([]EnvVersion, error) {
	var out []EnvVersion
	return out, c.call(http.MethodGet, envAPIPath(app, component, "/versions"), nil, &out)
}

func (c envAPI) UseAppEnvVersion(_ context.Context, app, component string, version int, by string) (AppEnv, error) {
	var out AppEnv
	return out, c.call(http.MethodPost, envAPIPath(app, component, "/use"), map[string]any{"version": version, "requested_by": by}, &out)
}

func (c envAPI) WireAppEnv(_ context.Context, app, component, by string) error {
	return c.call(http.MethodPost, envAPIPath(app, component, "/wire"), map[string]any{"requested_by": by}, nil)
}

func (c envAPI) PutTeamSettings(_ context.Context, s TeamSettings) (TeamSettings, error) {
	var out TeamSettings
	return out, c.call(http.MethodPut, "/api/team-settings", s, &out)
}

func (c envAPI) GetTeamSettings(_ context.Context) (TeamSettings, error) {
	var out TeamSettings
	return out, c.call(http.MethodGet, "/api/team-settings", nil, &out)
}

func (c envAPI) EnvWork(_ context.Context, wait time.Duration) (EnvWork, error) {
	var out EnvWork
	path := "/api/env/work"
	if wait > 0 {
		path += "?wait=" + url.QueryEscape(wait.String())
	}
	return out, c.call(http.MethodGet, path, nil, &out)
}

func (c envAPI) AppEnvValues(_ context.Context, app, component string, version int) (EnvValues, error) {
	var out EnvValues
	return out, c.call(http.MethodGet, envAPIPath(app, component, "/values")+"&version="+strconv.Itoa(version), nil, &out)
}

func (c envAPI) ReportAppEnv(_ context.Context, app string, r model.EnvReport) error {
	return c.call(http.MethodPost, "/api/apps/"+url.PathEscape(app)+"/env/report", r, nil)
}
