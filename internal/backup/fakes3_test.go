package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 is an in-process S3 on 127.0.0.1 that keeps objects in memory and
// checks every request's Signature Version 4 against the one key it knows.
type fakeS3 struct {
	t       *testing.T
	srv     *httptest.Server
	access  string
	secret  string
	region  string
	mu      sync.Mutex
	objects map[string][]byte
	bucket  string
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{t: t, access: "AKFAKEACCESS1234", secret: "fake-secret-key-0123456789", region: "fra1", objects: map[string][]byte{}, bucket: "backups"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	if !strings.HasPrefix(f.srv.Listener.Addr().String(), "127.0.0.1:") {
		t.Fatalf("the fake S3 must listen on 127.0.0.1, not %s", f.srv.Listener.Addr())
	}
	t.Cleanup(f.srv.Close)
	return f
}

// target is a target pointing at the fake with its key.
func (f *fakeS3) target() Target {
	return Target{Endpoint: strings.TrimPrefix(f.srv.URL, "http://"), Bucket: f.bucket, Path: "stacks/s1", Region: f.region,
		AccessKeyID: f.access, SecretAccessKey: f.secret, insecure: true}
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if !f.signedOK(r, body) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != f.bucket {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "<Error><Code>NoSuchBucket</Code></Error>")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		f.objects[key] = body
	case http.MethodGet:
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(b)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// signedOK recomputes the request's signature from its own signed headers
// with the fake's secret and compares, and checks the payload hash.
func (f *fakeS3) signedOK(r *http.Request, body []byte) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+f.access+"/") {
		return false
	}
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		return false
	}
	date, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil || time.Since(date) > 15*time.Minute {
		return false
	}
	_, signedPart, _ := strings.Cut(auth, "SignedHeaders=")
	signed, _, _ := strings.Cut(signedPart, ",")
	// Rebuild the request with only the signed headers and sign it again.
	re, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for _, h := range strings.Split(signed, ";") {
		if h != "host" && h != "x-amz-date" && h != "x-amz-content-sha256" {
			re.Header.Set(h, r.Header.Get(h))
		}
	}
	signV4(re, Target{AccessKeyID: f.access, SecretAccessKey: f.secret, Region: f.region}, hex.EncodeToString(sum[:]), date)
	return re.Header.Get("Authorization") == auth
}
