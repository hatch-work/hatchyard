package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Ask's custom tools, run by the console when the agent calls them. Every
// tool is read-only, reads with the stack's read-only overview key (never
// the operator key), checks the asker's team and role on every call, and
// hides secrets and server addresses before anything goes to Claude.
const (
	// askResultMax caps one tool result sent to Claude, in bytes.
	askResultMax = 48 << 10
	// askStringMax caps one string inside a result, in characters.
	askStringMax = 4000
	// askToolsPerTurn caps the data reads of one answer.
	askToolsPerTurn = 60
	// askToolTimeout bounds one tool call.
	askToolTimeout = 20 * time.Second
)

// askCaller is who an answer is for, as of this tool call.
type askCaller struct {
	TeamID    int64
	AccountID int64
	Role      Role
	ConvID    string
	GoalID    string
	TurnID    string
}

// askToolResult is what goes back to the agent.
type askToolResult struct {
	Text    string
	IsError bool
}

func toolErr(msg string) askToolResult { return askToolResult{Text: msg, IsError: true} }

// runAskTool runs one custom tool call. A refusal is a result the agent
// reads, in plain words, never a crash.
func (s *Server) runAskTool(ctx context.Context, c askCaller, name string, input json.RawMessage) askToolResult {
	ctx, cancel := context.WithTimeout(ctx, askToolTimeout)
	defer cancel()
	var args map[string]any
	if len(input) > 0 && string(input) != "null" {
		if err := json.Unmarshal(input, &args); err != nil {
			return toolErr("The arguments are not a JSON object.")
		}
	}
	str := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	switch name {
	case "list_stacks":
		s.setAskStatus(c, "Looking at your team's stacks")
		return s.askListStacks(ctx, c)
	case "stack_summary":
		s.setAskStatus(c, "Reading the summary of "+shorten(str("stack")))
		return s.askStackSummary(ctx, c, str("stack"))
	case "list_read_tools":
		if c.Role == RoleContributor {
			return toolErr(askContributorNote)
		}
		s.setAskStatus(c, "Looking at the tools on "+shorten(str("stack")))
		return s.askListTools(ctx, c, str("stack"))
	case "call_read_tool":
		if c.Role == RoleContributor {
			return toolErr(askContributorNote)
		}
		tool := str("tool")
		s.setAskStatus(c, "Reading "+shorten(tool)+" on "+shorten(str("stack")))
		var targs map[string]any
		switch v := args["arguments"].(type) {
		case nil:
			targs = map[string]any{}
		case map[string]any:
			targs = v
		default:
			return toolErr("arguments must be a JSON object.")
		}
		return s.askCallTool(ctx, c, str("stack"), tool, targs)
	case "report_metric":
		return s.askReportMetric(c, str("name"), args["value"], str("unit"))
	}
	return toolErr("There is no tool named " + shorten(name) + ".")
}

const askContributorNote = "This person is a contributor on the team. Their role reads stack summaries only (stack_summary), not individual gateway tools. Answer from the summaries and say so."

func (s *Server) setAskStatus(c askCaller, status string) {
	if err := s.store.SetAskTurnStatus(c.TurnID, status); err != nil {
		s.log.ErrorContext(context.Background(), "an Ask status could not be saved", "err", err)
	}
}

// askInstalls is the team's stacks the caller may read, as the overview
// has them: one install per stack.
func (s *Server) askInstalls(c askCaller) ([]Install, error) {
	ins, err := s.store.TeamInstalls(c.TeamID, s.now())
	if err != nil {
		return nil, err
	}
	return s.dedupeStacks(ins, c.AccountID), nil
}

// askStack finds a stack by its name.
func (s *Server) askStack(c askCaller, name string) (*Install, askToolResult, bool) {
	if name == "" {
		return nil, toolErr("Give the stack's name, as list_stacks gives it."), false
	}
	ins, err := s.askInstalls(c)
	if err != nil {
		return nil, toolErr("The team's stacks could not be read."), false
	}
	for i := range ins {
		if ins[i].Name == name {
			return &ins[i], askToolResult{}, true
		}
	}
	return nil, toolErr("There is no stack named " + shorten(name) + " in this team. Call list_stacks."), false
}

func (s *Server) askListStacks(ctx context.Context, c askCaller) askToolResult {
	ins, err := s.askInstalls(c)
	if err != nil {
		return toolErr("The team's stacks could not be read.")
	}
	reads := s.gatherOverview(ctx, c.TeamID, ins, c.AccountID)
	type stackOut struct {
		Name      string   `json:"name"`
		Domain    string   `json:"domain,omitempty"`
		Answered  bool     `json:"answered"`
		Problem   string   `json:"problem,omitempty"`
		ReadAt    string   `json:"read_at,omitempty"`
		ReadTools []string `json:"read_tools"`
	}
	out := []stackOut{}
	for _, sr := range reads {
		row := rowOf(sr.In)
		so := stackOut{Name: sr.In.Name, Domain: row.Domain, Answered: sr.Problem == "", Problem: sr.Problem, ReadTools: []string{}}
		if !sr.ReadAt.IsZero() {
			so.ReadAt = sr.ReadAt.UTC().Format(time.RFC3339)
		}
		if k, err := s.store.OverviewKey(sr.In.ID); err == nil {
			for _, g := range k.Grants {
				if b, ok := strings.CutSuffix(g, ":read"); ok {
					so.ReadTools = append(so.ReadTools, b)
				}
			}
		}
		out = append(out, so)
	}
	note := "Stacks the person's team runs. Use stack_summary for one stack's repositories, builds, deploys and apps."
	if c.Role != RoleContributor {
		note += " Use list_read_tools and call_read_tool for more detail."
	}
	return askJSON(map[string]any{"stacks": out, "note": note, "as_of": s.now().UTC().Format(time.RFC3339)})
}

func (s *Server) askStackSummary(ctx context.Context, c askCaller, name string) askToolResult {
	in, bad, ok := s.askStack(c, name)
	if !ok {
		return bad
	}
	reads := s.gatherOverview(ctx, c.TeamID, []Install{*in}, c.AccountID)
	if len(reads) == 0 || reads[0].Snap == nil {
		msg := "Nothing has been read from " + in.Name + " yet"
		if len(reads) > 0 && reads[0].Problem != "" {
			msg += ": " + reads[0].Problem
		}
		return toolErr(msg + ".")
	}
	sn := *reads[0].Snap
	if c.Role == RoleContributor {
		// Like the overview: a contributor sees the tool an AI called, not
		// whose key or what it touched.
		calls := make([]snapCall, len(sn.Calls))
		for i, cl := range sn.Calls {
			calls[i] = snapCall{At: cl.At, Tool: cl.Tool, Status: cl.Status, Key: "a teammate's AI key"}
		}
		sn.Calls = calls
	}
	res := map[string]any{"stack": in.Name, "summary": sn, "read_at": reads[0].ReadAt.UTC().Format(time.RFC3339)}
	if reads[0].Problem != "" {
		res["problem"] = "The newest read failed (" + reads[0].Problem + "), so this is older data."
	}
	return askJSON(res)
}

// askReads is what Ask may call on one stack: the tools listed in the read
// scope of a bundle whose read scope the key holds. Default deny: a tool
// the gateway lists but no read scope names is never called, whatever the
// gateway would allow.
type askReads map[string]bool

// askSession opens an MCP session with the stack's read-only key, and
// works out the tools it may call from the gateway's own bundle scopes.
func (s *Server) askSession(ctx context.Context, in *Install) (*mcp.ClientSession, askReads, error) {
	lock := s.stackLock(in.ID)
	lock.Lock()
	plain, k, rc, err := s.freshReader(ctx, in)
	lock.Unlock()
	if err != nil {
		return nil, nil, err
	}
	bundles, err := rc.ListBundles(ctx)
	if err != nil {
		return nil, nil, err
	}
	apps, err := s.store.AskBundles(in.ID)
	if err != nil {
		return nil, nil, err
	}
	reads := askReads{}
	for _, b := range bundles {
		if askNeverRead[b.Name] || !slices.Contains(k.Grants, b.Name+":read") {
			continue
		}
		// An app's tools only once a team admin turned them on for Ask on
		// this stack: their arguments go to whatever the app calls.
		if !slices.Contains(overviewTools, b.Name) && !apps[b.Name] {
			continue
		}
		for _, t := range b.Scopes["read"] {
			// A scope names its bundle's own tools only.
			if strings.HasPrefix(t, b.Name+".") {
				reads[t] = true
			}
		}
	}
	sess, err := s.overviewSession(ctx, in, plain)
	return sess, reads, err
}

// askReadable reports whether Ask may call a tool on a stack.
func askReadable(reads askReads, tool string) bool { return reads[tool] }

func (s *Server) askTools(ctx context.Context, sess *mcp.ClientSession, k askReads) ([]*mcp.Tool, error) {
	var out []*mcp.Tool
	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		if askReadable(k, t.Name) {
			out = append(out, t)
		}
		if len(out) >= 500 {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Server) askListTools(ctx context.Context, c askCaller, name string) askToolResult {
	in, bad, ok := s.askStack(c, name)
	if !ok {
		return bad
	}
	sess, k, err := s.askSession(ctx, in)
	if err != nil {
		return toolErr(in.Name + " could not be reached: " + overviewProblemOf(err).msg)
	}
	defer sess.Close()
	tools, err := s.askTools(ctx, sess, k)
	if err != nil {
		return toolErr("The tools of " + in.Name + " could not be listed.")
	}
	type toolOut struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		InputSchema json.RawMessage `json:"input_schema,omitempty"`
	}
	out := []toolOut{}
	for _, t := range tools {
		to := toolOut{Name: t.Name, Description: cutRunes(t.Description, 400)}
		if raw, err := json.Marshal(t.InputSchema); err == nil && len(raw) <= 4096 {
			to.InputSchema = raw
		}
		out = append(out, to)
	}
	return askJSON(map[string]any{"stack": in.Name, "tools": out, "note": "All of these only read. Call one with call_read_tool."})
}

func (s *Server) askCallTool(ctx context.Context, c askCaller, name, tool string, args map[string]any) askToolResult {
	in, bad, ok := s.askStack(c, name)
	if !ok {
		return bad
	}
	if !askToolName.MatchString(tool) {
		return toolErr("Give a tool's name as list_read_tools gives it.")
	}
	if why := askArgsTooBig(args); why != "" {
		return toolErr(why)
	}
	sess, k, err := s.askSession(ctx, in)
	if err != nil {
		return toolErr(in.Name + " could not be reached: " + overviewProblemOf(err).msg)
	}
	defer sess.Close()
	if !askReadable(k, tool) {
		return toolErr(tool + " is not a read tool Ask can call on " + in.Name + ". Call list_read_tools.")
	}
	tools, err := s.askTools(ctx, sess, k)
	if err != nil {
		return toolErr("The tools of " + in.Name + " could not be listed.")
	}
	if !slices.ContainsFunc(tools, func(t *mcp.Tool) bool { return t.Name == tool }) {
		return toolErr(tool + " is not a read tool Ask can call on " + in.Name + ". Call list_read_tools.")
	}
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		if ctx.Err() != nil {
			return toolErr(in.Name + " did not answer in time.")
		}
		return toolErr("The call failed on " + in.Name + ".")
	}
	var parts []string
	for _, ct := range res.Content {
		if t, ok := ct.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	text := strings.Join(parts, "\n")
	var v any
	var body any
	if json.Unmarshal([]byte(text), &v) == nil {
		body = askRedact(v, "")
	} else {
		body = askRedactText(text)
	}
	out := map[string]any{"stack": in.Name, "tool": tool, "result": body}
	if res.IsError {
		out["error"] = true
		return askToolResult{Text: askFit(out).Text, IsError: true}
	}
	return askFit(out)
}

// Bounds on what the agent sends to a tool: a read needs names, ids and
// filters, not text. Long values would let injected text carry data out
// in a third party's query string.
const (
	askArgStringMax = 200
	askArgsMax      = 2048
)

// askArgsTooBig says, in words, why a tool's arguments are refused, or "".
func askArgsTooBig(args map[string]any) string {
	raw, err := json.Marshal(args)
	if err != nil || len(raw) > askArgsMax {
		return fmt.Sprintf("The arguments are too long (at most %d bytes). A read needs names, ids and filters only.", askArgsMax)
	}
	var walk func(v any) bool
	walk = func(v any) bool {
		switch t := v.(type) {
		case string:
			return utf8.RuneCountInString(t) <= askArgStringMax
		case map[string]any:
			for _, x := range t {
				if !walk(x) {
					return false
				}
			}
		case []any:
			for _, x := range t {
				if !walk(x) {
					return false
				}
			}
		}
		return true
	}
	if !walk(args) {
		return fmt.Sprintf("An argument is too long (at most %d characters). A read needs names, ids and filters only.", askArgStringMax)
	}
	return ""
}

var askToolName = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[A-Za-z0-9_.-]{1,120}$`)

func (s *Server) askReportMetric(c askCaller, name string, value any, unit string) askToolResult {
	name = cutRunes(oneLine(name), 80)
	if name == "" {
		return toolErr("Give the metric a name.")
	}
	f, ok := value.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return toolErr("value must be a number.")
	}
	if err := s.store.PutAskReading(c.ConvID, c.GoalID, name, f, cutRunes(oneLine(unit), 40), s.now()); err != nil {
		return toolErr("The number could not be saved.")
	}
	return askJSON(map[string]any{"saved": true, "name": name, "value": f})
}

// --- results: secrets and addresses hidden, size capped ---

func askJSON(v any) askToolResult {
	return askFit(askRedact(roundTrip(v), ""))
}

// roundTrip turns typed values into plain JSON values, so askRedact sees
// every field by its JSON name.
func roundTrip(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// askFit marshals v within askResultMax, dropping items from its longest
// list (and saying so) when it does not fit.
func askFit(v any) askToolResult {
	raw, err := json.Marshal(v)
	if err != nil {
		return toolErr("The result could not be encoded.")
	}
	for tries := 0; len(raw) > askResultMax && tries < 40; tries++ {
		if !trimLongest(v) {
			break
		}
		raw, _ = json.Marshal(v)
	}
	if len(raw) > askResultMax {
		cut := string(raw[:askResultMax])
		for !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		raw, _ = json.Marshal(map[string]any{"truncated": true, "note": "The result was too large; this is its beginning as text. Ask for less (a limit, a page, one repository).", "partial": cut})
	}
	return askToolResult{Text: string(raw)}
}

// trimLongest halves the longest list found in v (searching maps and
// lists) and records how many items were left out. It reports whether it
// cut anything.
func trimLongest(v any) bool {
	var best *[]any
	var bestParent map[string]any
	var bestKey string
	var walk func(x any, parent map[string]any, key string)
	walk = func(x any, parent map[string]any, key string) {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if l, ok := val.([]any); ok {
					if best == nil || len(l) > len(*best) {
						l := l
						best, bestParent, bestKey = &l, t, k
					}
				}
				walk(val, t, k)
			}
		case []any:
			for _, e := range t {
				walk(e, nil, "")
			}
		}
	}
	walk(v, nil, "")
	if best == nil || len(*best) < 2 || bestParent == nil {
		return false
	}
	keep := len(*best) / 2
	bestParent[bestKey] = (*best)[:keep]
	bestParent[bestKey+"_left_out"] = fmt.Sprintf("%d more items were left out to fit; ask for fewer", len(*best)-keep)
	return true
}

var (
	// askSecretKeyWords mark a JSON key whose value is secret.
	askSecretKeyWords = map[string]bool{"token": true, "tokens": true, "secret": true, "secrets": true, "password": true, "passwords": true,
		"passwd": true, "authorization": true, "cookie": true, "cookies": true, "apikey": true, "apikeys": true, "credential": true,
		"credentials": true, "privatekey": true, "privatekeys": true}
	askSecretShapes = regexp.MustCompile(`(?:hy_|ghp_|gho_|ghs_|github_pat_|glpat-|sk-ant-|sk-|sk_live_|sk_test_|rk_live_|xox[abprs]-|AKIA|ASIA)[A-Za-z0-9_\-]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`)
	askPrivateKey   = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	askAssignments  = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY|ACCESS_?KEY)[A-Z0-9_]*)(\s*[:=]\s*)("[^"]*"|'[^']*'|\S+)`)
	askBearer       = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]{8,}`)
	// askHighEntropy are long runs that mix upper and lower case letters
	// and digits, such as an AWS secret key or a random token. Commit
	// hashes and UUIDs (lowercase hex) are kept.
	askHighEntropy = regexp.MustCompile(`[A-Za-z0-9+/_=-]{32,}`)
	askURLUser     = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
	askIPv4        = regexp.MustCompile(`\b\d{1,3}(?:[.-]\d{1,3}){3}\b`)
	askIPv6Cand    = regexp.MustCompile(`[0-9A-Fa-f:]*:[0-9A-Fa-f:]*:[0-9A-Fa-f:.]*`)
)

// askSecretKey reports whether a JSON key names a secret.
func askSecretKey(k string) bool {
	parts := strings.FieldsFunc(camelSplit(k), func(r rune) bool { return r == '_' || r == '-' || r == '.' || r == ' ' })
	for i, p := range parts {
		// A bare "key" is often an id (an app's key, a map key) and stays;
		// api_key, private_key, secret_key and access_key do not.
		if p == "key" && i > 0 && (parts[i-1] == "api" || parts[i-1] == "private" || parts[i-1] == "secret" || parts[i-1] == "access") {
			return true
		}
		if askSecretKeyWords[p] {
			return true
		}
	}
	return false
}

func camelSplit(s string) string {
	var b strings.Builder
	var prev rune
	for _, r := range s {
		if r >= 'A' && r <= 'Z' && ((prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9')) {
			b.WriteByte('_')
		}
		b.WriteRune(r)
		prev = r
	}
	return strings.ToLower(b.String())
}

// askRedact hides secret values (by key name or shape) and server
// addresses in a JSON value, and cuts long strings.
func askRedact(v any, key string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if askSecretKey(k) {
				if val == nil || val == "" {
					out[k] = val
				} else {
					out[k] = "[hidden]"
				}
				continue
			}
			out[k] = askRedact(val, k)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = askRedact(e, key)
		}
		return out
	case string:
		return askRedactText(t)
	}
	return v
}

// askRedactText hides secrets and server addresses inside free text.
func askRedactText(s string) string { return redactText(s, askStringMax) }

func redactText(s string, maxRunes int) string {
	s = askPrivateKey.ReplaceAllString(s, "[private key hidden]")
	s = askSecretShapes.ReplaceAllString(s, "[hidden]")
	s = askAssignments.ReplaceAllString(s, "$1$2[hidden]")
	s = askBearer.ReplaceAllString(s, "$1 [hidden]")
	s = askHighEntropy.ReplaceAllStringFunc(s, func(m string) string {
		var up, low, dig bool
		for _, r := range m {
			switch {
			case r >= 'A' && r <= 'Z':
				up = true
			case r >= 'a' && r <= 'z':
				low = true
			case r >= '0' && r <= '9':
				dig = true
			}
		}
		if up && low && dig {
			return "[hidden]"
		}
		return m
	})
	s = askURLUser.ReplaceAllString(s, "$1[hidden]@")
	s = askIPv4.ReplaceAllStringFunc(s, func(m string) string {
		if _, err := netip.ParseAddr(strings.ReplaceAll(m, "-", ".")); err == nil {
			return "[address hidden]"
		}
		return m
	})
	s = askIPv6Cand.ReplaceAllStringFunc(s, func(m string) string {
		if a, err := netip.ParseAddr(strings.Trim(m, ":.")); err == nil && a.Is6() {
			return "[address hidden]"
		}
		return m
	})
	return cutRunes(s, maxRunes)
}

func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// errAskStop ends a turn: the asker's access ended or the stack is gone.
var errAskStop = errors.New("stop")
