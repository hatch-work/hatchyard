package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/config"
)

// DNSRecord is one record in a DigitalOcean domain.
type DNSRecord struct {
	ID   int64
	Type string
	Name string
	Data string
	TTL  int
	// Domain is the zone the console made the record in. It is stored
	// with the record and never sent to DigitalOcean in the record.
	Domain string
	// App is the id of the private app the record names (privnames.go);
	// "" for the workspace's own records. Stored only, like Domain.
	App string
}

// DNSClient is the part of the DigitalOcean domains API the console uses to
// give each ordered workspace its own name. The tests use a fake; only
// NewDigitalOceanDNS ever reaches DigitalOcean.
type DNSClient interface {
	// CheckDomain reads domain, to prove the token can use it.
	CheckDomain(ctx context.Context, domain string) error
	// CreateRecord adds r to domain and returns the new record's id.
	CreateRecord(ctx context.Context, domain string, r DNSRecord) (int64, error)
	// DeleteRecord removes one record. A record that is already gone is not
	// an error.
	DeleteRecord(ctx context.Context, domain string, id int64) error
}

// WorkspaceNames turns on a DNS name for each ordered workspace
// (HATCHYARD_WORKSPACE_DOMAIN). A nil *WorkspaceNames means names are off.
type WorkspaceNames struct {
	DNS    DNSClient
	Domain string
}

// NewDigitalOceanDNS is the real DNS client for api.digitalocean.com. It uses
// the same API as NewDigitalOcean but its own token.
func NewDigitalOceanDNS(token string) DNSClient {
	return newDOAPI("https://api.digitalocean.com", token, nil)
}

// dnsRecordName is a record name the console will create: a workspace's
// name, a wildcard of one, or one app's name under one (<app>.<slug>,
// privnames.go). A workspace name is checkSlug's shape.
var dnsRecordName = regexp.MustCompile(`^(\*\.|[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)?[a-z][a-z0-9-]{1,30}[a-z0-9]$`)

type doRecordRequest struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"`
}

func (c *doAPI) CheckDomain(ctx context.Context, domain string) error {
	if err := config.ValidateDomain(domain); err != nil {
		return err
	}
	err := c.do(ctx, "check domain", http.MethodGet, "/v2/domains/"+domain, nil, nil, http.StatusOK)
	if errors.Is(err, errDropletGone) {
		return &doError{op: "check domain", status: http.StatusNotFound, msg: "the domain is not in this account"}
	}
	return err
}

func (c *doAPI) CreateRecord(ctx context.Context, domain string, r DNSRecord) (int64, error) {
	if err := config.ValidateDomain(domain); err != nil {
		return 0, err
	}
	// A TXT record may also be an ACME challenge (acme.go); every other
	// name keeps the general rule.
	if !dnsRecordName.MatchString(r.Name) && (r.Type != "TXT" || !acmeChallengeName.MatchString(r.Name)) {
		return 0, errors.New("the console only creates records with a plain lower-case name")
	}
	body := doRecordRequest{Type: r.Type, Name: r.Name, Data: r.Data, TTL: r.TTL}
	var out struct {
		Record struct {
			ID int64 `json:"id"`
		} `json:"domain_record"`
	}
	err := c.do(ctx, "create record", http.MethodPost, "/v2/domains/"+domain+"/records", body, &out, http.StatusCreated, http.StatusOK)
	if errors.Is(err, errDropletGone) {
		return 0, errors.New("DigitalOcean create record: status 404: the domain is not in this account")
	}
	if err != nil {
		return 0, err
	}
	if out.Record.ID <= 0 {
		return 0, errors.New("DigitalOcean create record: the answer had no record id")
	}
	return out.Record.ID, nil
}

func (c *doAPI) DeleteRecord(ctx context.Context, domain string, id int64) error {
	if err := config.ValidateDomain(domain); err != nil {
		return err
	}
	if id <= 0 {
		return fmt.Errorf("%d is not a record id", id)
	}
	err := c.do(ctx, "delete record", http.MethodDelete, "/v2/domains/"+domain+"/records/"+strconv.FormatInt(id, 10), nil, nil, http.StatusNoContent)
	if errors.Is(err, errDropletGone) {
		return nil // already gone
	}
	return err
}
