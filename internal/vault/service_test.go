package vault

import (
	"errors"
	"strings"
	"testing"
)

func TestServiceTypeIsForTheConsoleOnly(t *testing.T) {
	e := newEnv(t)
	key := "sk-ant-api03-" + strings.Repeat("k", 40)
	if _, _, err := e.v.ServiceValues(e.ctx, team1, "anthropic.ask_key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no key: %v", err)
	}
	// A personal key of the type is not the team's.
	if _, err := e.v.Create(e.ctx, dev, NewCredential{Type: "anthropic.ask_key", Label: "mine", Personal: true, Values: map[string]string{"key": key}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.v.ServiceValues(e.ctx, team1, "anthropic.ask_key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a personal key was used: %v", err)
	}
	c, err := e.v.Create(e.ctx, admin, NewCredential{Type: "anthropic.ask_key", Label: "ask", Values: map[string]string{"key": key}})
	if err != nil {
		t.Fatal(err)
	}
	vals, got, err := e.v.ServiceValues(e.ctx, team1, "anthropic.ask_key")
	if err != nil || vals["key"] != key || got.ID != c.ID {
		t.Fatalf("service values: %v %v", got, err)
	}
	// Another team never sees it; other types are refused.
	if _, _, err := e.v.ServiceValues(e.ctx, team2, "anthropic.ask_key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another team: %v", err)
	}
	if _, _, err := e.v.ServiceValues(e.ctx, team1, "github.token"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an app type through ServiceValues: %v", err)
	}
	// It is never bound to an app or resolved for one.
	if err := e.v.Bind(e.ctx, admin, c.ID, "app-1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bind: %v", err)
	}
	if err := e.v.RequestBind(e.ctx, dev, c.ID, "app-1"); err == nil {
		t.Fatal("a bind request was taken")
	}
	if _, err := e.v.Resolve(e.ctx, team1, "app-1", Ref{CredentialID: c.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("resolve by id: %v", err)
	}
	if _, err := e.v.Resolve(e.ctx, team1, "app-1", Ref{Type: "anthropic.ask_key", Owner: "team"}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("resolve by type: %v", err)
	}
	// Two team keys: ambiguous, never a guess.
	if _, err := e.v.Create(e.ctx, admin, NewCredential{Type: "anthropic.ask_key", Label: "ask2", Values: map[string]string{"key": key + "x"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.v.ServiceValues(e.ctx, team1, "anthropic.ask_key"); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("two keys: %v", err)
	}
}
