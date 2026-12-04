package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Probe checks a target before it is saved: it writes one small object
// with a signed request (AWS Signature Version 4), reads it back and
// deletes it. A wrong key, bucket or endpoint fails here, at setup, not
// at the first backup at night. client nil means a client with a 30s
// timeout that follows no redirects.
func Probe(ctx context.Context, t Target, client *http.Client) error {
	if err := t.Check(); err != nil {
		return err
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	key := "hatchyard-probe-" + randomSuffix()
	if t.Path != "" {
		key = t.Path + "/" + key
	}
	body := []byte("hatchyard backup check\n")
	if err := s3Do(ctx, client, t, http.MethodPut, key, body, nil); err != nil {
		return fmt.Errorf("could not write to %s: %w", t, err)
	}
	var got bytes.Buffer
	if err := s3Do(ctx, client, t, http.MethodGet, key, nil, &got); err != nil {
		return fmt.Errorf("wrote to %s but could not read it back: %w", t, err)
	}
	if !bytes.Equal(got.Bytes(), body) {
		return fmt.Errorf("wrote to %s but read back something else", t)
	}
	if err := s3Do(ctx, client, t, http.MethodDelete, key, nil, nil); err != nil {
		return fmt.Errorf("could not delete the check file in %s (the key must be allowed to delete, for old backups to be pruned): %w", t, err)
	}
	return nil
}

// s3Do sends one signed path-style request for an object.
func s3Do(ctx context.Context, client *http.Client, t Target, method, key string, body []byte, out io.Writer) error {
	u := t.scheme() + "://" + t.Endpoint + "/" + t.Bucket + "/" + escapePath(key)
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(body))
	sum := sha256.Sum256(body)
	signV4(req, t, hex.EncodeToString(sum[:]), time.Now())
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("the endpoint did not answer: %v", scrubURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		switch resp.StatusCode {
		case http.StatusForbidden, http.StatusUnauthorized:
			return fmt.Errorf("the endpoint refused the access key (HTTP %d); check access_key_id and secret_access_key, and that the key may write to bucket %s", resp.StatusCode, t.Bucket)
		case http.StatusNotFound:
			return fmt.Errorf("there is no bucket %s at %s (HTTP 404)", t.Bucket, t.Endpoint)
		case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			return fmt.Errorf("the bucket is in another region (HTTP %d); check region and endpoint", resp.StatusCode)
		}
		return fmt.Errorf("the endpoint answered HTTP %d", resp.StatusCode)
	}
	if out != nil {
		_, err = io.Copy(out, io.LimitReader(resp.Body, 1<<20))
		return err
	}
	return nil
}

// scrubURLError drops the URL from a transport error; it holds nothing
// secret, but the sentence reads better without it.
func scrubURLError(err error) error {
	if ue, ok := err.(*url.Error); ok {
		return ue.Err
	}
	return err
}

// escapePath escapes each segment of an object key the way Signature
// Version 4 wants for S3: RFC 3986 unreserved characters stay, / stays.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = uriEncode(s)
	}
	return strings.Join(segs, "/")
}

func uriEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// signV4 signs req for S3 with the target's key: host and every header
// already set are signed, with x-amz-date and x-amz-content-sha256.
func signV4(req *http.Request, t Target, payloadHash string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	day := amzDate[:8]
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for k, vs := range req.Header {
		headers[strings.ToLower(k)] = strings.TrimSpace(strings.Join(vs, ","))
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	canon := strings.Join([]string{req.Method, canonicalURI(req.URL), canonicalQuery(req.URL), canonHeaders.String(), signed, payloadHash}, "\n")
	scope := day + "/" + t.Region + "/s3/aws4_request"
	h := sha256.Sum256([]byte(canon))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA256([]byte("AWS4"+t.SecretAccessKey), day)
	k = hmacSHA256(k, t.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+t.AccessKeyID+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

func canonicalURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}
	return p
}

func canonicalQuery(u *url.URL) string {
	q := u.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := q[k]
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k)+"="+uriEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
