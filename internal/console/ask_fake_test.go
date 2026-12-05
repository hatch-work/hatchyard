package console

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMA is a fake of the Managed Agents and Files APIs, on 127.0.0.1 only.
// Each session follows a script: every time the console sends a user event
// (the question, or a tool result) the next step's events are added, as if
// the agent had answered.
type fakeMA struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// keys are the API keys seen (the SDK sends them as a bearer token);
	// bodies every request body.
	keys   []string
	bodies []string
	paths  []string
	agents int // agents made
	envs   int
	// sessions' events and remaining scripts
	events  map[string][]map[string]any
	scripts map[string][]askStep
	// script is copied to each new session.
	script []askStep
	// files written by each session, and their bodies by id
	files  map[string][]map[string]any
	bodyOf map[string][]byte
	// results are the tool results the console sent, in order.
	results []map[string]any
	// fail, when set, answers every request with this status.
	fail    int
	nextID  int
	cost    string
	session int
	// checkResult is what the setup check session reports; missing
	// libraries are false.
	checkResult map[string]bool
	// interrupts counts user.interrupt events; agentGone makes agent
	// updates answer 404 (the key moved to another organisation).
	interrupts int
	agentGone  bool
	archived   []string
	clock      int
}

// askStep is what the agent does after one user event: the events it adds
// and the files it writes.
type askStep struct {
	events []map[string]any
	files  map[string][]byte
}

func toolUse(id, name string, input map[string]any) map[string]any {
	return map[string]any{"type": "agent.custom_tool_use", "id": id, "name": name, "input": input}
}

func agentSays(text string) map[string]any {
	return map[string]any{"type": "agent.message", "content": []map[string]any{{"type": "text", "text": text}}}
}

func idle(reason string, extra ...map[string]any) map[string]any {
	e := map[string]any{"type": "session.status_idle", "stop_reason": map[string]any{"type": reason}}
	for _, x := range extra {
		for k, v := range x {
			e[k] = v
		}
	}
	return e
}

func newFakeMA(t *testing.T) *fakeMA {
	f := &fakeMA{t: t, events: map[string][]map[string]any{}, scripts: map[string][]askStep{}, files: map[string][]map[string]any{}, bodyOf: map[string][]byte{}, cost: "42"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMA) id(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s_%04d", prefix, f.nextID)
}

func (f *fakeMA) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Header.Get("X-Api-Key")
	if a, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		key = a
	}
	f.keys = append(f.keys, key)
	f.bodies = append(f.bodies, string(body))
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	if f.fail != 0 {
		w.WriteHeader(f.fail)
		fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`)
		return
	}
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	p := strings.TrimPrefix(r.URL.Path, "/v1/")
	parts := strings.Split(p, "/")
	switch {
	case r.Method == "POST" && p == "environments":
		f.envs++
		reply(map[string]any{"id": f.id("env"), "type": "environment", "name": "hatchyard-ask"})
	case r.Method == "POST" && len(parts) == 3 && parts[0] == "environments" && parts[2] == "archive":
		f.archived = append(f.archived, parts[1])
		reply(map[string]any{"id": parts[1], "type": "environment"})
	case r.Method == "POST" && p == "agents":
		f.agents++
		reply(map[string]any{"id": f.id("agent"), "type": "agent", "version": 1})
	case r.Method == "POST" && len(parts) == 2 && parts[0] == "agents":
		if f.agentGone {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"type":"error","error":{"type":"not_found_error","message":"no agent"}}`)
			return
		}
		reply(map[string]any{"id": parts[1], "type": "agent", "version": 2})
	case r.Method == "POST" && p == "sessions":
		f.session++
		sid := f.id("sesn")
		f.scripts[sid] = append([]askStep(nil), f.script...)
		reply(map[string]any{"id": sid, "type": "session", "status": "idle"})
	case r.Method == "GET" && len(parts) == 2 && parts[0] == "sessions":
		reply(map[string]any{"id": parts[1], "type": "session", "usage": map[string]any{
			"input_tokens": 1200, "output_tokens": 300, "cache_read_input_tokens": 50, "active_seconds": 12.5,
			"list_cost": map[string]any{"amount": f.cost, "currency": "USD"}}})
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "events":
		sid := parts[1]
		if r.Method == "GET" {
			// created_at[gte] filters on processed_at, like the API.
			list := f.events[sid]
			if gte := r.URL.Query().Get("created_at[gte]"); gte != "" {
				since, err := time.Parse(time.RFC3339Nano, gte)
				if err != nil {
					w.WriteHeader(400)
					return
				}
				var out []map[string]any
				for _, e := range list {
					if t, err := time.Parse(time.RFC3339Nano, e["processed_at"].(string)); err == nil && !t.Before(since) {
						out = append(out, e)
					}
				}
				list = out
			}
			reply(map[string]any{"data": list, "next_page": nil})
			return
		}
		var in struct {
			Events []map[string]any `json:"events"`
		}
		if err := json.Unmarshal(body, &in); err != nil {
			w.WriteHeader(400)
			return
		}
		// Like the API: a message while a tool call waits for its result
		// is refused.
		for _, e := range in.Events {
			if e["type"] == "user.message" && f.pendingTool(sid) {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"session is waiting for tool results"}}`)
				return
			}
		}
		var out []map[string]any
		check := false
		for _, e := range in.Events {
			f.add(sid, e)
			out = append(out, e)
			switch e["type"] {
			case "user.custom_tool_result":
				f.results = append(f.results, e)
			case "user.interrupt":
				f.interrupts++
			case "user.message":
				raw, _ := json.Marshal(e)
				check = strings.Contains(string(raw), askCheckMarker)
			}
		}
		if check {
			res := map[string]bool{"openpyxl": true, "pptx": true, "matplotlib": true}
			for k, v := range f.checkResult {
				res[k] = v
			}
			b, _ := json.Marshal(res)
			f.add(sid, agentSays("done"))
			f.add(sid, idle("end_turn"))
			f.addFile(sid, "ask_check.json", b)
			reply(map[string]any{"data": out})
			return
		}
		if in.Events[0]["type"] == "user.interrupt" {
			f.add(sid, idle("end_turn"))
			reply(map[string]any{"data": out})
			return
		}
		// The agent's next step.
		if len(f.scripts[sid]) > 0 && !f.pendingTool(sid) {
			st := f.scripts[sid][0]
			f.scripts[sid] = f.scripts[sid][1:]
			for _, e := range st.events {
				c := map[string]any{}
				for k, v := range e {
					c[k] = v
				}
				f.add(sid, c)
			}
			for name, b := range st.files {
				f.addFile(sid, name, b)
			}
		}
		reply(map[string]any{"data": out})
	case r.Method == "GET" && p == "files":
		reply(map[string]any{"data": f.files[r.URL.Query().Get("scope_id")], "next_page": nil})
	case r.Method == "GET" && len(parts) == 3 && parts[0] == "files" && parts[2] == "content":
		b, ok := f.bodyOf[parts[1]]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(b)
	default:
		w.WriteHeader(404)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"not_found_error","message":"no route %s"}}`, r.URL.Path)
	}
}

// add appends an event with an id and a processed_at time.
func (f *fakeMA) add(sid string, e map[string]any) {
	if e["id"] == nil {
		e["id"] = f.id("sevt")
	}
	f.clock++
	e["processed_at"] = time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC).Add(time.Duration(f.clock) * time.Millisecond).Format(time.RFC3339Nano)
	f.events[sid] = append(f.events[sid], e)
}

func (f *fakeMA) addFile(sid, name string, b []byte) {
	fid := f.id("file")
	f.bodyOf[fid] = b
	f.files[sid] = append(f.files[sid], map[string]any{"id": fid, "type": "file", "filename": name, "size_bytes": len(b), "mime_type": "application/octet-stream", "created_at": "2026-12-04T09:00:00Z"})
}

// pendingTool reports whether a tool call of the session waits for its
// result.
func (f *fakeMA) pendingTool(sid string) bool {
	done := map[any]bool{}
	for _, e := range f.events[sid] {
		if e["type"] == "user.custom_tool_result" {
			done[e["custom_tool_use_id"]] = true
		}
	}
	for _, e := range f.events[sid] {
		if e["type"] == "agent.custom_tool_use" && !done[e["id"]] {
			return true
		}
	}
	return false
}

// use points the server's Ask at the fake.
func (f *fakeMA) use(e *testEnv) {
	rt := newAskRuntime(&sdkAI{base: f.srv.URL + "/", hc: f.srv.Client()})
	rt.poll = 5 * 1e6 // 5ms
	e.srv.ask = rt
}

func (f *fakeMA) allBodies() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.bodies, "\n")
}
