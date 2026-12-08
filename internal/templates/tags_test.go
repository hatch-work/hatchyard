package templates_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
)

func TestRegistryTagsFollowsPagesWithAToken(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:library/postgres:pull" {
				t.Errorf("token scope %q", r.URL.Query().Get("scope"))
			}
			fmt.Fprint(w, `{"token":"t1"}`)
		case r.Header.Get("Authorization") != "Bearer t1":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v2/library/postgres/tags/list" && r.URL.Query().Get("last") == "":
			w.Header().Set("Link", `</v2/library/postgres/tags/list?n=1000&last=17.1>; rel="next"`)
			fmt.Fprint(w, `{"name":"library/postgres","tags":["16.4","17.1"]}`)
		case r.URL.Path == "/v2/library/postgres/tags/list":
			fmt.Fprint(w, `{"name":"library/postgres","tags":["17.12","latest"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	reg := templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
	tags, err := reg.Tags(context.Background(), "docker.io/library/postgres")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tags, ","); got != "16.4,17.1,17.12,latest" {
		t.Errorf("tags %s", got)
	}
}

func TestRegistryTagsRefusesAnotherHostsPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://198.51.100.7/v2/x/tags/list?last=a>; rel="next"`)
		fmt.Fprint(w, `{"tags":["a"]}`)
	}))
	defer srv.Close()
	reg := templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
	if _, err := reg.Tags(context.Background(), "ghcr.io/o/x"); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("want a refusal, got %v", err)
	}
}

func TestRegistryTagsCapsTheAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"tags":["`+strings.Repeat("a", 3<<20)+`"]}`)
	}))
	defer srv.Close()
	reg := templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
	if _, err := reg.Tags(context.Background(), "ghcr.io/o/x"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want a size refusal, got %v", err)
	}
}

func TestRegistryTagsRefusesPrivateRegistries(t *testing.T) {
	if _, err := (templates.Registry{}).Tags(context.Background(), "registry.example.test/o/x"); err == nil || !strings.Contains(err.Error(), "not a public registry") {
		t.Fatalf("got %v", err)
	}
}

func TestRegistryCreatedReadsTheNewestPlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/library/postgres/manifests/17.13":
			fmt.Fprint(w, `{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[
				{"annotations":{"org.opencontainers.image.created":"2026-12-01T10:00:00Z"}},
				{"annotations":{"org.opencontainers.image.created":"2026-12-02T08:00:00Z"}},
				{"annotations":{"vnd.docker.reference.type":"attestation-manifest"}}]}`)
		case "/v2/library/postgres/manifests/17.12":
			fmt.Fprint(w, `{"schemaVersion":2}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	reg := templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
	got, ok, err := reg.Created(context.Background(), "docker.io/library/postgres:17.13")
	if err != nil || !ok {
		t.Fatalf("got %v %v", ok, err)
	}
	if want := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("created %v, want %v", got, want)
	}
	if _, ok, err := reg.Created(context.Background(), "docker.io/library/postgres:17.12"); err != nil || ok {
		t.Errorf("an image without the annotation: ok %v err %v", ok, err)
	}
	if _, _, err := reg.Created(context.Background(), "docker.io/library/postgres:9"); err == nil {
		t.Error("a missing tag gave no error")
	}
}

func TestPublicClientRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := templates.PublicClient(5*time.Second, func(string) bool { return true })
	if _, err := c.Get(srv.URL); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("want a refusal of 127.0.0.1, got %v", err)
	}
}
