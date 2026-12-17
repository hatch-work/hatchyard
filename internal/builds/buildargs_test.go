package builds

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/buildargs"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// An app's settings reach its build the way docker build --build-arg gives
// them: A, plain and declared with ARG, is given; B, declared but secret,
// is not, and the log says why; C, plain but not declared, is neither
// given nor said. No value is in the log.
func TestBuildGetsDeclaredSettings(t *testing.T) {
	h := newHarness(t)
	h.gw.settings = []gateway.BuildSetting{
		{Name: "A", Value: "https://api.example.com/v1", HasValue: true},
		// The gateway never sends a secret's value; one here must still
		// not reach the build.
		{Name: "B", Secret: true, Value: "b-secret-value", HasValue: true},
		{Name: "C", Value: "c-plain-value", HasValue: true},
	}
	h.api.dockerfile = "FROM node:22 AS build\nARG A\nRUN npm run build\n\nFROM nginx\n# ARG C would be here\nARG B=fallback \\\n    UNSET=1\n"
	h.start(h.svc)
	rec := h.deliver(h.svc.Handler(), "/hooks/builds/yard/site", h.secretFor("yard/site"), "push", push("refs/heads/main", testCommit))
	var out struct{ Build int64 }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if state := h.waitFinal(out.Build); state != model.BuildSucceeded {
		b, _ := h.st.GetBuild(out.Build)
		t.Fatalf("state %s: %+v", state, b)
	}
	jobs := h.kc.jobsOfRole("image-build")
	if len(jobs) != 1 {
		t.Fatalf("%d build jobs", len(jobs))
	}
	var buildArgs []string
	for _, c := range jobs[0].Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if strings.HasPrefix(a, "--build-arg") {
				buildArgs = append(buildArgs, a)
			}
		}
		if len(c.Command) != 0 {
			t.Errorf("container %s runs a command", c.Name)
		}
		for _, e := range c.Env {
			if strings.Contains(e.Value, "value") {
				t.Errorf("container %s has env %s", c.Name, e.Name)
			}
		}
	}
	if len(buildArgs) != 1 || buildArgs[0] != "--build-arg=A=https://api.example.com/v1" {
		t.Fatalf("build args %q", buildArgs)
	}
	spec, _ := json.Marshal(jobs[0])
	if strings.Contains(string(spec), "b-secret-value") || strings.Contains(string(spec), "c-plain-value") {
		t.Fatal("a value the build must not get is in its Job")
	}
	log, _ := h.st.BuildLog(out.Build)
	if !strings.Contains(log, buildargs.SecretWords("B")) || !strings.Contains(log, "B is a secret, so the build doesn't get it; your app reads it when it runs.") {
		t.Fatalf("log lacks the secret line: %q", log)
	}
	if !strings.Contains(log, "build args: A.") {
		t.Fatalf("log does not name A: %q", log)
	}
	for _, s := range []string{"C ", "C,", "C.", "https://api.example.com", "b-secret-value", "c-plain-value", "UNSET"} {
		if strings.Contains(log, s) {
			t.Fatalf("log has %q: %q", s, log)
		}
	}
}

// With no settings, the build reads no Dockerfile and gets no build args.
func TestBuildWithoutSettings(t *testing.T) {
	h := newHarness(t)
	h.api.dockerfile = "FROM alpine\nARG A\n"
	h.start(h.svc)
	rec := h.deliver(h.svc.Handler(), "/hooks/builds/yard/site", h.secretFor("yard/site"), "push", push("refs/heads/main", testCommit))
	var out struct{ Build int64 }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if state := h.waitFinal(out.Build); state != model.BuildSucceeded {
		t.Fatalf("state %s", state)
	}
	for _, a := range h.api.auth {
		if strings.Contains(a, "/raw/Dockerfile") {
			t.Fatalf("the Dockerfile was read: %s", a)
		}
	}
	for _, a := range h.kc.jobsOfRole("image-build")[0].Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(a, "--build-arg") {
			t.Fatalf("build arg %s", a)
		}
	}
	if log, _ := h.st.BuildLog(out.Build); strings.Contains(log, "== settings ==") {
		t.Fatalf("log %q", log)
	}
}
