package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// A refusal with a reason code keeps it (Reason), stays ErrConflict, and
// keeps the gateway's sentence (RefusalText); one without has none.
func TestClientRefusalReason(t *testing.T) {
	answer := `{"error":"This server doesn't have room for x.","reason":"no_room"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := client.New(srv.URL, "key")
	err := c.CheckRoom(context.Background(), gateway.RoomInput{What: "x", Apps: []gateway.RoomApp{{Recipe: "y"}}})
	if client.Reason(err) != gateway.ReasonNoRoom || !errors.Is(err, client.ErrConflict) || client.StatusCode(err) != http.StatusConflict ||
		client.RefusalText(err) != "This server doesn't have room for x." {
		t.Fatalf("with a reason: %v (%q)", err, client.Reason(err))
	}
	answer = `{"error":"an app named x already exists"}`
	_, err = c.CreateApp(context.Background(), gateway.AppInput{Name: "x"})
	if client.Reason(err) != "" || client.RefusalText(err) != "an app named x already exists" {
		t.Fatalf("without: %v", err)
	}
}
