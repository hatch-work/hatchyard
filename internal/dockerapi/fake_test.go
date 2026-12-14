package dockerapi

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

// fakeDaemon is a Docker daemon in memory, speaking the API's shapes for
// the calls the client makes. It deliberately ignores list filters, so the
// tests see the client's own label check.
type fakeDaemon struct {
	t  *testing.T
	mu sync.Mutex

	version    string // fixture file for GET /version
	pull       string // fixture file for POST /images/create
	images     map[string]bool
	containers map[string]*Container
	networks   map[string]*Network
	volumes    map[string]*Volume
	logs       []byte
	// health is what a container's health reads as, by name; the next
	// state after each read comes from healthSeq.
	healthSeq map[string][]string

	// execs are the commands of exec calls; execIn the last one's stdin;
	// execExit the exit code every exec reads as.
	execs    [][]string
	execIn   string
	execExit int

	calls   []string
	queries []string
	created []dockerguard.ContainerSpec
	srv     *httptest.Server
}

func newFake(t *testing.T) (*fakeDaemon, *Client) {
	t.Helper()
	f := &fakeDaemon{
		t: t, version: "version.json", pull: "pull.jsonl",
		images:     map[string]bool{},
		containers: map[string]*Container{},
		networks:   map[string]*Network{},
		volumes:    map[string]*Volume{},
		healthSeq:  map[string][]string{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f, newHTTP(f.srv.URL, f.srv.Client())
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *fakeDaemon) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// addContainer puts a container on the fake daemon. Tests call the add
// and set helpers while a request from an earlier step may still be in
// serve, so they take f.mu; serve, which holds it, uses the put forms.
func (f *fakeDaemon) addContainer(name string, labels map[string]string, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putContainer(name, labels, status)
}

func (f *fakeDaemon) putContainer(name string, labels map[string]string, status string) {
	ct := &Container{ID: name, Name: "/" + name}
	ct.Config.Labels = labels
	ct.State.Status = status
	ct.State.Running = status == "running"
	f.containers[name] = ct
}

// setHealth sets the health states a container reads as, in order.
func (f *fakeDaemon) setHealth(name string, seq ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthSeq[name] = seq
}

func (f *fakeDaemon) addNetwork(name string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putNetwork(name, labels)
}

func (f *fakeDaemon) putNetwork(name string, labels map[string]string) {
	f.networks[name] = &Network{ID: name, Name: name, Driver: "bridge", Labels: labels}
}

func (f *fakeDaemon) addVolume(name string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putVolume(name, labels)
}

func (f *fakeDaemon) putVolume(name string, labels map[string]string) {
	f.volumes[name] = &Volume{Name: name, Driver: "local", Labels: labels}
}

func managed(app string, extra ...string) map[string]string {
	m := map[string]string{dockerguard.LabelManaged: dockerguard.ManagedValue, dockerguard.LabelApp: app}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

func (f *fakeDaemon) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter, what string) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"message":"No such ` + what + `"}`))
}

func (f *fakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := strings.CutPrefix(r.URL.Path, "/v"+APIVersion)
	if !ok {
		http.Error(w, `{"message":"unversioned call"}`, http.StatusBadRequest)
		return
	}
	f.calls = append(f.calls, r.Method+" "+p)
	f.queries = append(f.queries, r.URL.RawQuery)
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case p == "/version":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(f.t, f.version))
	case p == "/images/create" && r.Method == http.MethodPost:
		_, _ = w.Write(fixture(f.t, f.pull))
		if !strings.Contains(f.pull, "error") {
			f.images[r.URL.Query().Get("fromImage")+"@"+r.URL.Query().Get("tag")] = true
		}
	case parts[0] == "images" && strings.HasSuffix(p, "/json"):
		ref := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		name, digest, _ := strings.Cut(ref, "@")
		if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
			name = name[:i]
		}
		if !f.images[name+"@"+digest] {
			notFound(w, "image")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(f.t, "image.json"))

	case p == "/containers/create":
		var spec dockerguard.ContainerSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, `{"message":"bad body"}`, http.StatusBadRequest)
			return
		}
		name := r.URL.Query().Get("name")
		spec.Name = name
		f.created = append(f.created, spec)
		f.putContainer(name, spec.Labels, "created")
		f.writeJSON(w, map[string]any{"Id": name, "Warnings": []string{}})
	case p == "/containers/json":
		var out []ContainerSummary
		for _, c := range f.containers {
			out = append(out, ContainerSummary{ID: c.ID, Names: []string{c.Name}, State: c.State.Status, Labels: c.Config.Labels})
		}
		f.writeJSON(w, out)
	case parts[0] == "containers" && len(parts) >= 2:
		ct, ok := f.containers[parts[1]]
		if !ok {
			notFound(w, "container")
			return
		}
		op := ""
		if len(parts) == 3 {
			op = parts[2]
		}
		switch {
		case r.Method == http.MethodGet && op == "json":
			if seq := f.healthSeq[ct.ID]; len(seq) > 0 {
				ct.State.Health = &Health{Status: seq[0]}
				if seq[0] == "unhealthy" {
					ct.State.Health.Log = []struct {
						ExitCode int    `json:"ExitCode"`
						Output   string `json:"Output"`
					}{{ExitCode: 1, Output: "connection refused"}}
				}
				if len(seq) > 1 {
					f.healthSeq[ct.ID] = seq[1:]
				}
			}
			f.writeJSON(w, ct)
		case op == "start":
			ct.State.Status, ct.State.Running = "running", true
			w.WriteHeader(http.StatusNoContent)
		case op == "stop":
			ct.State.Status, ct.State.Running = "exited", false
			w.WriteHeader(http.StatusNoContent)
		case op == "restart":
			w.WriteHeader(http.StatusNoContent)
		case op == "rename":
			delete(f.containers, ct.ID)
			ct.ID, ct.Name = r.URL.Query().Get("name"), "/"+r.URL.Query().Get("name")
			f.containers[ct.ID] = ct
			w.WriteHeader(http.StatusNoContent)
		case op == "logs":
			w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
			_, _ = w.Write(f.logs)
		case r.Method == http.MethodDelete && op == "":
			delete(f.containers, ct.ID)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && op == "exec":
			var body struct {
				AttachStdin bool
				Cmd         []string
				User        string
				Env         []string
				Privileged  bool
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, `{"message":"bad body"}`, http.StatusBadRequest)
				return
			}
			f.execs = append(f.execs, body.Cmd)
			w.WriteHeader(http.StatusCreated)
			f.writeJSON(w, map[string]string{"Id": "exec1"})
		default:
			http.Error(w, `{"message":"unknown call"}`, http.StatusNotImplemented)
		}

	case p == "/exec/exec1/start":
		// Take over the connection as the daemon does: 101, then read
		// stdin to its end and answer with framed output.
		_, _ = io.ReadAll(r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, `{"message":"no hijack"}`, http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = rw.Flush()
		in, _ := io.ReadAll(rw)
		f.execIn = string(in)
		_, _ = conn.Write(frame(1, "out:"+string(in)))
		_, _ = conn.Write(frame(2, "warn"))
	case p == "/exec/exec1/json":
		f.writeJSON(w, map[string]any{"Running": false, "ExitCode": f.execExit})
	case p == "/networks/create":
		var body struct {
			Name   string
			Labels map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.putNetwork(body.Name, body.Labels)
		w.WriteHeader(http.StatusCreated)
		f.writeJSON(w, map[string]string{"Id": body.Name})
	case p == "/networks":
		var out []Network
		for _, n := range f.networks {
			out = append(out, *n)
		}
		f.writeJSON(w, out)
	case parts[0] == "networks" && len(parts) >= 2:
		n, ok := f.networks[parts[1]]
		if !ok {
			notFound(w, "network")
			return
		}
		switch {
		case r.Method == http.MethodGet:
			f.writeJSON(w, n)
		case r.Method == http.MethodDelete:
			delete(f.networks, parts[1])
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}

	case p == "/volumes/create":
		var body VolumeSpec
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v, ok := f.volumes[body.Name]; ok {
			f.writeJSON(w, v)
			return
		}
		f.putVolume(body.Name, body.Labels)
		w.WriteHeader(http.StatusCreated)
		f.writeJSON(w, f.volumes[body.Name])
	case p == "/volumes":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(f.t, "volumes.json"))
	case parts[0] == "volumes" && len(parts) == 2:
		v, ok := f.volumes[parts[1]]
		if !ok {
			notFound(w, "volume")
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.volumes, parts[1])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		f.writeJSON(w, v)
	default:
		http.Error(w, `{"message":"page not found"}`, http.StatusNotFound)
	}
}

// frame is one frame of Docker's multiplexed output.
func frame(stream byte, s string) []byte {
	b := make([]byte, 8, 8+len(s))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(s)))
	return append(b, s...)
}

// newBlockingServer answers nothing until block is closed.
func newBlockingServer(t *testing.T, block chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
