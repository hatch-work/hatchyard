package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// MaxRequestBody caps a request to /mcp or /api.
const MaxRequestBody = 1 << 20

// anonWindow is how often one address's unauthenticated requests get an audit row.
const anonWindow = 10 * time.Second

type ctxKey int

const keyCtx ctxKey = 1

// keyFrom returns the authenticated key stored on the request context.
func keyFrom(ctx context.Context) (Key, bool) {
	k, ok := ctx.Value(keyCtx).(Key)
	return k, ok
}

// Handler serves the gateway: /healthz (open), /mcp (bearer key, grants,
// limits, audit), /api/scans (the scans:report grant) and /api/ (operator
// key); and, on its setup host only, the setup proxy (setup.go).
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintln(w, "ok")
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: MaxRequestBody})
	mux.Handle("/mcp", g.authenticate(g.limit(mcpHandler)))
	// Where an MCP client finds the console that signs people in (RFC
	// 9728), when one is trusted.
	mux.HandleFunc("GET "+protectedResourcePath, g.protectedResource(""))
	mux.HandleFunc("GET "+protectedResourcePath+"/mcp", g.protectedResource("/mcp"))
	// /api/scans is open to the scans:report grant, not only operators; the
	// more specific pattern wins over /api/.
	mux.Handle("POST /api/scans", g.authenticate(http.HandlerFunc(g.apiPostScan)))
	// Likewise the CI pipeline's build tokens: the registry:push grant only.
	mux.Handle("POST /api/registry/build-tokens", g.authenticate(http.HandlerFunc(g.apiBuildToken)))
	// And the changes:report grant: what a pipeline outside the gateway
	// built, for the commit's change.
	mux.Handle("POST "+CandidatesPath, g.authenticate(http.HandlerFunc(g.apiPostCandidates)))
	// And, with the same grant, the build args of a commit whose change is
	// building (env_build_api.go).
	mux.Handle("POST "+BuildSettingsPath, g.authenticate(http.HandlerFunc(g.apiBuildSettings)))
	// The agent's routes: the agent grant only, never an operator key.
	g.registerAgentRoutes(mux)
	g.registerBackupAgentRoutes(mux)
	g.registerHealthAgentRoutes(mux)
	g.registerEnvAgentRoutes(mux)
	// The in-cluster registry's token realm: basic auth as its pull user,
	// pull-only tokens. No gateway key: containerd cannot send one.
	mux.Handle("GET "+registryauth.TokenPath, g.registryTokenHandler())
	// The build queue's Gitea webhook: no key, a per-repository signature.
	if g.buildHook != nil {
		mux.Handle(BuildHookPattern, g.buildHook)
	}
	if g.api != nil {
		mux.Handle("/api/", g.authenticate(g.api))
	}
	// The private network: a connector joins with its code, no key
	// (network_join.go); the machine's tunnel reads the devices with its
	// own token (network_peers.go).
	mux.HandleFunc("POST "+JoinPath, g.serveJoin)
	mux.Handle("GET "+netpeers.PeersPath, g.peersHandler())
	// The setup host serves the setup proxy and nothing else (setup.go).
	setupHost := g.setupHost()
	return trace(requestID(recovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Traefik's forwardAuth for private apps, on the gateway's
		// in-cluster name only (door.go).
		if isDoorCheck(r) {
			g.serveDoorCheck(w, r)
			return
		}
		// A private app's door: start, callback and signout on its own
		// addresses, whether it runs or sleeps.
		if strings.HasPrefix(r.URL.Path, model.DoorPrefix) {
			if e, ok := g.doorEntryFor(hostOnly(r.Host)); ok && e.App.Private() {
				g.serveDoor(w, r, e)
				return
			}
		}
		// An app's address that reaches the gateway is the waker's: the
		// app sleeps (sleep.go). It never reaches the API.
		if e, ok := g.wakerFor(hostOnly(r.Host)); ok {
			g.serveWaker(w, r, e)
			return
		}
		if setupHost != "" && hostOnly(r.Host) == setupHost {
			g.serveSetup(w, r, setupHost)
			return
		}
		mux.ServeHTTP(w, r)
	}))))
}

// recovery turns a panic into a plain 500 and one Error line, with the
// request's trace and request IDs and the stack, that names only the path:
// not the query string, the caller's address or the panic's value, which
// may hold anything.
func recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				stack := debug.Stack()
				if len(stack) > maxPanicStack {
					stack = stack[:maxPanicStack]
				}
				slog.ErrorContext(r.Context(), "a request failed unexpectedly", "kind", "panic", "path", r.URL.Path, "stack", string(stack))
				http.Error(w, "Something went wrong on the gateway. Try again in a moment.", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// maxPanicStack caps the stack trace a panic line carries.
const maxPanicStack = 8 << 10

// requestID takes the caller's X-Request-ID when it is exactly 16
// lower-case hex digits and makes a new one otherwise; an invalid header
// is ignored, never echoed. The ID rides the request context, so every
// line logged for the request, and the work it queues, carries it; it
// comes back in X-Request-ID.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(obs.RequestIDHeader)
		if !obs.ValidRequestID(id) {
			id = obs.NewRequestID()
		}
		r.Header.Set(obs.RequestIDHeader, id)
		w.Header().Set(obs.RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(obs.WithRequestID(r.Context(), id)))
	})
}

// trace continues the caller's W3C trace when it sent a valid traceparent and
// starts a new one otherwise. The ID rides the request context and comes
// back in X-Trace-Id; an invalid header is ignored, never echoed.
func trace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := obs.ParseTraceparent(r.Header.Get("traceparent"))
		if !ok {
			id = obs.NewTraceID()
		}
		w.Header().Set("X-Trace-Id", id)
		next.ServeHTTP(w, r.WithContext(obs.WithTrace(r.Context(), id)))
	})
}

// hostOnly is a Host header as a name to route by: lower case, without
// its port and without a trailing dot.
func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// recordAnon audits an unauthenticated request at most once per address per
// anonWindow, so anyone on the internet cannot fill the log.
func (g *Gateway) recordAnon(r *http.Request, status Status, note string) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	now := time.Now()
	if last, ok := g.anonSeen.Load(host); ok && now.Sub(last.(time.Time)) < anonWindow {
		return
	}
	g.anonSeen.Store(host, now)
	_ = g.Record(r.Context(), Call{Tool: r.URL.Path, Status: status, Error: note})
}

// authenticate checks the body size and the bearer key, audits refusals and
// puts the key on the context.
func (g *Gateway) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := bodyCap(r)
		if r.ContentLength > limit {
			over := fmt.Sprintf("the request body is over %d MiB", limit>>20) + tooLargeHint(r)
			g.recordAnon(r, StatusRefused, over)
			http.Error(w, over, http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		key, err := g.Authenticate(r.Context(), trimBearer(r.Header.Get("Authorization")))
		switch {
		case errors.Is(err, ErrRevoked):
			_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: r.URL.Path, Status: StatusRevoked, Error: "this key was revoked"})
			w.Header().Set("WWW-Authenticate", g.bearerChallenge())
			http.Error(w, "this key was revoked", http.StatusUnauthorized)
			return
		case errors.Is(err, ErrUnauthenticated):
			g.recordAnon(r, StatusUnauthenticated, "no valid key")
			w.Header().Set("WWW-Authenticate", g.bearerChallenge())
			http.Error(w, "a valid key is required", http.StatusUnauthorized)
			return
		case err != nil:
			if g.opts.OnAuditError != nil {
				g.opts.OnAuditError(err)
			}
			http.Error(w, "the gateway could not check the key; try again shortly", http.StatusInternalServerError)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), keyCtx, key)))
	})
}

// limiters holds one token bucket per key name.
type limiters struct {
	mu sync.Mutex
	m  map[string]*rate.Limiter
}

func (l *limiters) get(name string, per int) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*rate.Limiter{}
	}
	lim, ok := l.m[name]
	if !ok || lim.Burst() != per {
		lim = rate.NewLimiter(rate.Limit(float64(per)/60), per)
		l.m[name] = lim
	}
	return lim
}

// limit enforces CallsPerMinute per key with a burst of the same size.
func (g *Gateway) limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, _ := keyFrom(r.Context())
		if !g.limiters.get(key.Name, g.opts.CallsPerMinute).Allow() {
			_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: r.URL.Path, Status: StatusRateLimited, Error: fmt.Sprintf("over %d calls a minute", g.opts.CallsPerMinute)})
			w.Header().Set("Retry-After", "10")
			http.Error(w, fmt.Sprintf("this key is over its limit of %d calls a minute", g.opts.CallsPerMinute), http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serverFor builds an MCP server for the request's key. Every registered tool
// is added so a refused call is a proper tool error with an audit row; the
// middleware filters tools/list down to what the key may call.
func (g *Gateway) serverFor(r *http.Request) *mcp.Server {
	key, ok := keyFrom(r.Context())
	if !ok {
		return nil
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "hatchyard", Version: "0"}, &mcp.ServerOptions{
		Instructions: g.whereInstructions(key),
	})
	g.mu.RLock()
	for _, t := range g.tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		srv.AddTool(&mcp.Tool{Name: t.Name, Description: describeFor(t), InputSchema: schema}, g.callTool(key))
	}
	g.mu.RUnlock()
	srv.AddReceivingMiddleware(g.filterToolList(key))
	return srv
}

// noGrant is the one message for a tool the key may not call, whether the
// tool exists or not, so a key cannot learn the names of tools it cannot see.
func noGrant(key Key, tool string) string {
	return fmt.Sprintf("the key %s has no grant for %s", key.Name, tool)
}

// filterToolList keeps only the tools the key may call in tools/list answers,
// and turns a tools/call for a tool that does not exist into the same tool
// error a refused call gets, with an audit row.
func (g *Gateway) filterToolList(key Key) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				if params, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
					if _, found := g.Tool(params.Name); !found {
						_ = g.Record(ctx, Call{KeyName: key.Name, Tool: params.Name, ArgsSummary: SummarizeCall(params.Name, params.Arguments), Status: StatusNotFound, Error: "no such tool", RequestBytes: int64(len(params.Arguments))})
						return toolError(noGrant(key, params.Name)), nil
					}
				}
			}
			res, err := next(ctx, method, req)
			if err != nil || method != "tools/list" {
				return res, err
			}
			list, ok := res.(*mcp.ListToolsResult)
			if !ok {
				return res, nil
			}
			kept := make([]*mcp.Tool, 0, len(list.Tools))
			for _, t := range list.Tools {
				if g.Allowed(key, t.Name) {
					kept = append(kept, t)
				}
			}
			list.Tools = kept
			return list, nil
		}
	}
}

// callTool is the tools/call handler: grant check, the audit row before the
// call (a call that cannot be logged is not made), execution with panic
// recovery, and the outcome written to the row.
func (g *Gateway) callTool(key Key) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name := req.Params.Name
		args := req.Params.Arguments
		start := time.Now()
		tool, found := g.Tool(name)
		if !found || !g.Allowed(key, name) {
			status := StatusRefused
			if !found {
				status = StatusNotFound
			}
			_ = g.Record(ctx, Call{KeyName: key.Name, Tool: name, ArgsSummary: SummarizeCall(name, args), Status: status, Error: noGrant(key, name), RequestBytes: int64(len(args))})
			return toolError(noGrant(key, name)), nil
		}
		guard := g.guardTool(ctx, key, tool, args)
		if guard == nil {
			guard = g.guardRelease(ctx, name)
		}
		if err := guard; err != nil {
			_ = g.Record(ctx, Call{KeyName: key.Name, Tool: name, ArgsSummary: SummarizeCall(name, args), Status: StatusRefused, Error: err.Error(), RequestBytes: int64(len(args))})
			return toolError(scrubError(err.Error())), nil
		}
		id, err := g.begin(ctx, Call{KeyName: key.Name, Tool: name, ArgsSummary: SummarizeCall(name, args), RequestBytes: int64(len(args))})
		if err != nil {
			return toolError(err.Error()), nil
		}
		ctx = context.WithValue(ctx, keyCtx, key)
		out, err := g.executeSafely(ctx, tool, args)
		if err != nil {
			var ue *UpstreamError
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				g.finish(ctx, id, StatusUpstreamTimeout, "the tool did not answer in time", time.Since(start), 0, 0)
				g.logToolFailure(ctx, slog.LevelError, name, key, "the tool did not answer in time", 0)
				return toolError("the tool did not answer in time"), nil
			case errors.As(err, &ue):
				g.finish(ctx, id, StatusUpstreamError, ue.Error(), time.Since(start), ue.Status, len(ue.Body))
				// A 4xx is the tool refusing this call (a name that
				// does not exist, a bad argument): the caller's to fix,
				// so a warning. Anything else is the tool failing.
				level := slog.LevelError
				if ue.Status >= 400 && ue.Status < 500 {
					level = slog.LevelWarn
				}
				g.logToolFailure(ctx, level, name, key, ue.Error(), ue.Status)
				return toolError(scrubError(ue.Error())), nil
			default:
				g.finish(ctx, id, StatusHandlerError, err.Error(), time.Since(start), 0, 0)
				g.logToolFailure(ctx, slog.LevelError, name, key, err.Error(), 0)
				return toolError(scrubError(err.Error())), nil
			}
		}
		g.finish(ctx, id, StatusOK, "", time.Since(start), 0, len(out))
		g.noteProposal(ctx, key, name, args, out)
		g.noteStarter(ctx, key, name, args, out)
		if g.toolDone != nil {
			g.toolDone(name)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil
	}
}

// logToolFailure writes one line for a failed tool call: the tool, its
// building block, the calling key's name, the install and the error, scrubbed.
// The call's arguments are not logged: they may hold anything.
func (g *Gateway) logToolFailure(ctx context.Context, level slog.Level, tool string, key Key, errText string, upstreamStatus int) {
	bundle, _, _ := strings.Cut(tool, ".")
	attrs := []any{"kind", "tool_call", "tool", tool, "bundle", bundle, "caller", key.Name, "install", g.installID, "err", scrubError(errText)}
	if upstreamStatus != 0 {
		attrs = append(attrs, "upstream_status", upstreamStatus)
	}
	slog.Default().Log(ctx, level, "a tool call failed", attrs...)
}

// executeSafely turns a panic in a tool into an error, so one bad tool is a
// failed call and not an outage. The panic is logged with its stack. Every
// MCP and in-process tool call comes through here, so the release guard
// (argocd_guard.go) and the Gitea owner check (gitea_owners.go) run here
// too: before the call, and on a listing tool's answer.
func (g *Gateway) executeSafely(ctx context.Context, tool Tool, args json.RawMessage) (out json.RawMessage, err error) {
	defer func() {
		if r := recover(); r != nil {
			obs.LogPanic(ctx, "the tool "+tool.Name, r)
			err = fmt.Errorf("the tool failed unexpectedly (%v)", r)
		}
	}()
	if err := g.guardRelease(ctx, tool.Name); err != nil {
		return nil, err
	}
	if err := g.guardOwners(tool.Name, args); err != nil {
		return nil, err
	}
	if out, err = g.Execute(ctx, tool, args); err != nil {
		return nil, err
	}
	if tool.Name == "argocd.app_rollback" && !hasReleaseCap(ctx) {
		g.recordEmergencyRollback(ctx, args)
	}
	return filterGiteaAnswer(tool.Name, out)
}

func toolError(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}
