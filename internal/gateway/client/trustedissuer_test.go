package client_test

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// SetTrustedIssuer, TrustedIssuer and ClearTrustedIssuer on a real
// gateway: set, read back, refused when not valid, cleared.
func TestClientTrustedIssuer(t *testing.T) {
	c, g := harness(t)
	ctx := context.Background()
	if p, err := c.TrustedIssuer(ctx); err != nil || p != nil {
		t.Fatalf("none: %+v, %v", p, err)
	}
	want := gateway.TrustedIssuer{Issuer: "https://console.example.com", JWKSURI: "https://console.example.com/api/oauth/jwks", Audience: "https://gw.example.com", InstallID: 42, KidPrefix: "at-", Typ: "at+jwt", MaxTTL: 600}
	if err := c.SetTrustedIssuer(ctx, want); err != nil {
		t.Fatal(err)
	}
	if p, err := c.TrustedIssuer(ctx); err != nil || p == nil || *p != want || g.TrustedIssuerPolicy() == nil {
		t.Fatalf("read back: %+v, %v", p, err)
	}
	bad := want
	bad.JWKSURI = "http://console.example.com/api/oauth/jwks"
	if err := c.SetTrustedIssuer(ctx, bad); err == nil || !strings.Contains(err.Error(), "jwks_uri must be an https URL") {
		t.Fatalf("http jwks_uri: %v", err)
	}
	if err := c.ClearTrustedIssuer(ctx); err != nil {
		t.Fatal(err)
	}
	if p, err := c.TrustedIssuer(ctx); err != nil || p != nil || g.TrustedIssuerPolicy() != nil {
		t.Fatalf("cleared: %+v, %v", p, err)
	}
}
