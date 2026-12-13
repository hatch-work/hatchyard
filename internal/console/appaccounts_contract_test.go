package console

// The contract with the gateway: the request and answer bodies of PUT
// /api/door/app-client and PUT /api/door/people live in
// testdata/appaccounts/ at the repository root. The gateway's tests send
// exactly these requests; here they go through the real handlers and the
// answers must match field for field. Two values are substituted: the
// issuer (https://console.example.com in the files) and the install
// number in the query, which the files do not carry. A client_secret must
// be present and non-empty where the file has one, whatever its value, and
// absent where it has none.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	contractDir    = "../../testdata/appaccounts"
	contractIssuer = "https://console.example.com"
)

// contractFile reads a fixture.
func contractFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contractDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// matchContract checks body, an answer, against the fixture want.
func matchContract(t *testing.T, name, body, want string) {
	t.Helper()
	var got, exp map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%s: the answer is not a JSON object: %s", name, body)
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(want, contractIssuer, testPublicURL)), &exp); err != nil {
		t.Fatalf("%s: the fixture is not a JSON object: %v", name, err)
	}
	_, expSecret := exp["client_secret"]
	gotSecret, hasSecret := got["client_secret"]
	switch {
	case expSecret && (!hasSecret || gotSecret == "" || gotSecret == nil):
		t.Errorf("%s: no client_secret in %s", name, body)
	case !expSecret && hasSecret:
		t.Errorf("%s: a client_secret where none belongs", name)
	}
	delete(exp, "client_secret")
	delete(got, "client_secret")
	if !reflect.DeepEqual(got, exp) {
		t.Errorf("%s:\n got %v\nwant %v", name, got, exp)
	}
}

// contractFix is a team whose server's workspace is acme.example.com, with
// its admin account 1 and a developer, account 2, as the fixtures name
// them.
func contractFix(t *testing.T) *doorFix {
	t.Helper()
	e := newInstallEnv(t)
	f := newDoorFixIn(t, e, "admin@example.com", "192.0.2.180", strings.Repeat("c", 32), "https://yard.acme.example.com")
	_, devID := joinTeam(t, f.admin, "dev@example.com", "developer", "", "192.0.2.181")
	if f.adminID != 1 || devID != 2 {
		t.Fatalf("the fixtures name accounts 1 and 2; this console made %d and %d", f.adminID, devID)
	}
	return f
}

func TestAppClientContract(t *testing.T) {
	f := contractFix(t)
	req := contractFile(t, "app-client-put-request.json")
	rec := f.doorCall("PUT", f.appClientPath(), f.client, f.secret, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first call: %d %s", rec.Code, rec.Body.String())
	}
	matchContract(t, "app-client-put-response.json", rec.Body.String(), contractFile(t, "app-client-put-response.json"))
	rec = f.doorCall("PUT", f.appClientPath(), f.client, f.secret, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second call: %d %s", rec.Code, rec.Body.String())
	}
	matchContract(t, "app-client-put-again-response.json", rec.Body.String(), contractFile(t, "app-client-put-again-response.json"))
}

func TestPeopleContract(t *testing.T) {
	f := contractFix(t)
	rec := f.doorCall("PUT", f.peoplePath(), f.client, f.secret, contractFile(t, "people-put-request.json"))
	if rec.Code != http.StatusOK {
		t.Fatalf("people: %d %s", rec.Code, rec.Body.String())
	}
	matchContract(t, "people-put-response.json", rec.Body.String(), contractFile(t, "people-put-response.json"))
	rec = f.doorCall("PUT", f.peoplePath(), f.client, f.secret, contractFile(t, "people-put-stale-request.json"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale: %d %s", rec.Code, rec.Body.String())
	}
	matchContract(t, "people-put-stale-response.json", rec.Body.String(), contractFile(t, "people-put-stale-response.json"))
}

// Every fixture is JSON and checked here.
func TestContractFixturesAreUsed(t *testing.T) {
	es, err := os.ReadDir(contractDir)
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{"app-client-put-request.json": true, "app-client-put-response.json": true, "app-client-put-again-response.json": true,
		"people-put-request.json": true, "people-put-response.json": true, "people-put-stale-request.json": true, "people-put-stale-response.json": true}
	for _, e := range es {
		if !used[e.Name()] {
			t.Errorf("%s is not checked by any test", e.Name())
		}
		delete(used, e.Name())
		var v any
		if err := json.Unmarshal([]byte(contractFile(t, e.Name())), &v); err != nil {
			t.Errorf("%s is not JSON: %v", e.Name(), err)
		}
	}
	for n := range used {
		t.Errorf("%s is missing", n)
	}
}
