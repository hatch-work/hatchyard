package console

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Ask's eval seed (testdata/ask_evals.json). Each case is a realistic
// question, the read tools a good answer uses, and checks on what came
// back. TestAskEvalSeed runs every case in CI against a fake gateway with a
// scripted Claude that calls the case's tools: it proves each question's
// data is reachable through Ask's tools with the right role, that results
// carry the data the question needs and never a secret, and that the
// deliverable comes back checked and stored. TestAskEvalLive runs the same
// cases against the real Claude API, opt-in.

type askEvalCase struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	Want     string `json:"want"`
	Sources  []struct {
		Tool string         `json:"tool"`
		Args map[string]any `json:"args"`
	} `json:"sources"`
	Checks struct {
		ResultContains []string `json:"result_contains"`
		FileKind       string   `json:"file_kind"`
		Never          []string `json:"never"`
	} `json:"checks"`
}

func loadAskEvals(t *testing.T) []askEvalCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/ask_evals.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []askEvalCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) < 15 {
		t.Fatalf("the eval seed has %d cases, want at least 15", len(f.Cases))
	}
	return f.Cases
}

// evalWorld is a team admin with the stackFixture stack "Alpha", whose
// gateway records the MCP tools called.
type evalWorld struct {
	*askWorld
	mu     sync.Mutex
	called []string
}

func newEvalWorld(t *testing.T) *evalWorld {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", e.clock.Now())
	w := &evalWorld{}
	inner := g.mcp
	g.mcp = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &rpc) == nil && rpc.Method == "tools/call" {
			w.mu.Lock()
			w.called = append(w.called, rpc.Params.Name)
			w.mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(rw, r)
	})
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.150")
	a.mustSignIn("lead@example.test", "the lead's long password")
	id := a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	w.askWorld = &askWorld{e: e, admin: a, g: g, stack: id}
	return w
}

// evalFile is a minimal valid file of each kind.
func evalFile(t *testing.T, kind string) (string, []byte) {
	switch kind {
	case "xlsx":
		return "answer.xlsx", officeZip(t, "[Content_Types].xml", "xl/workbook.xml")
	case "pptx":
		return "answer.pptx", officeZip(t, "[Content_Types].xml", "ppt/presentation.xml")
	case "html":
		return "answer.html", []byte(askPage)
	}
	return "", nil
}

func TestAskEvalSeed(t *testing.T) {
	cases := loadAskEvals(t)
	w := newEvalWorld(t)
	w.ma = newFakeMA(t)
	w.ma.use(w.e)
	w.addKey()
	w.setup(t)
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			// The scripted agent: list the stacks, read each source, answer
			// and write the deliverable.
			steps := []askStep{{events: []map[string]any{toolUse("tu_ls", "list_stacks", nil), idle("requires_action")}}}
			for i, src := range c.Sources {
				var use map[string]any
				if strings.Contains(src.Tool, ".") {
					use = toolUse(fmt.Sprintf("tu_%d", i), "call_read_tool", map[string]any{"stack": "Alpha", "tool": src.Tool, "arguments": src.Args})
				} else {
					args := map[string]any{"stack": "Alpha"}
					for k, v := range src.Args {
						args[k] = v
					}
					use = toolUse(fmt.Sprintf("tu_%d", i), src.Tool, args)
				}
				steps = append(steps, askStep{events: []map[string]any{use, idle("requires_action")}})
			}
			last := askStep{events: []map[string]any{agentSays("Answer for " + c.ID + "."), idle("end_turn")}}
			if c.Checks.FileKind != "" {
				name, body := evalFile(t, c.Checks.FileKind)
				last.files = map[string][]byte{name: body}
			}
			steps = append(steps, last)
			w.ma.mu.Lock()
			w.ma.script = steps
			w.ma.results = nil
			w.ma.bodies = nil
			w.ma.mu.Unlock()

			conv := ask(t, w.admin, c.Question, c.Want)
			turns, _ := w.e.store.AskTurns(conv)
			if len(turns) != 1 || turns[0].State != "done" {
				t.Fatalf("turn %+v", turns)
			}
			w.ma.mu.Lock()
			results := w.ma.results
			w.ma.mu.Unlock()
			if len(results) != len(c.Sources)+1 {
				t.Fatalf("%d tool results for %d sources", len(results), len(c.Sources))
			}
			var all strings.Builder
			for i, r := range results {
				raw, _ := json.Marshal(r)
				if i > 0 && r["is_error"] == true {
					t.Errorf("source %s failed: %s", c.Sources[i-1].Tool, raw)
				}
				all.Write(raw)
			}
			got := strings.ToLower(all.String())
			for _, want := range c.Checks.ResultContains {
				if !strings.Contains(got, strings.ToLower(want)) {
					t.Errorf("no tool result has %q", want)
				}
			}
			page := w.admin.do("GET", "/ask/c/"+conv, nil).Body.String()
			sent := w.ma.allBodies()
			for _, never := range append(c.Checks.Never, gwKeyA) {
				if strings.Contains(sent, never) || strings.Contains(page, never) {
					t.Errorf("%q reached Claude or the page", never)
				}
			}
			arts, _ := w.e.store.AskArtifacts(conv)
			if c.Checks.FileKind == "" && len(arts) != 0 || c.Checks.FileKind != "" && (len(arts) != 1 || arts[0].Kind != c.Checks.FileKind) {
				t.Errorf("files %+v, want kind %q", arts, c.Checks.FileKind)
			}
		})
	}
}

// TestAskEvalLive runs the seed against the real Claude API with the key in
// HATCHYARD_ASK_LIVE_KEY, and the fake gateway. It costs money on that key
// (a few dollars for all cases) and is skipped without it.
func TestAskEvalLive(t *testing.T) {
	key := os.Getenv("HATCHYARD_ASK_LIVE_KEY")
	if key == "" {
		t.Skip("set HATCHYARD_ASK_LIVE_KEY to run Ask's evals against the real Claude API")
	}
	cases := loadAskEvals(t)
	w := newEvalWorld(t)
	rt := newAskRuntime(&sdkAI{hc: askHTTP()})
	rt.poll = 2 * time.Second
	w.e.srv.ask = rt
	w.admin.mustAddCredential(askKeyType, "Ask key", "team", url.Values{"f_key": {key}})
	w.setup(t)
	passed := 0
	for _, c := range cases {
		ok := t.Run(c.ID, func(t *testing.T) {
			w.mu.Lock()
			w.called = nil
			w.mu.Unlock()
			conv := ask(t, w.admin, c.Question, c.Want)
			turns, _ := w.e.store.AskTurns(conv)
			if len(turns) != 1 || turns[0].State != "done" {
				t.Fatalf("turn %+v", turns)
			}
			w.mu.Lock()
			called := strings.Join(w.called, " ")
			w.mu.Unlock()
			for _, src := range c.Sources {
				if strings.Contains(src.Tool, ".") && !strings.Contains(called, src.Tool) {
					t.Errorf("Claude did not read %s (it read: %s)", src.Tool, called)
				}
			}
			for _, never := range c.Checks.Never {
				if strings.Contains(turns[0].Answer, never) {
					t.Errorf("the answer has %q", never)
				}
			}
			arts, _ := w.e.store.AskArtifacts(conv)
			if c.Checks.FileKind != "" && (len(arts) == 0 || arts[0].Kind != c.Checks.FileKind) {
				t.Errorf("files %+v, want kind %q", arts, c.Checks.FileKind)
			}
			t.Logf("cost %d cents, %d tool calls, answer: %s", turns[0].CostCents, turns[0].ToolCalls, cutRunes(turns[0].Answer, 300))
		})
		if ok {
			passed++
		}
	}
	t.Logf("%d of %d cases passed", passed, len(cases))
}
