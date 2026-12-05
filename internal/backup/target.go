// Package backup backs up a stack's data and puts it back
// (docs/specs/2026-12-05-hatchyard-backups.md).
//
// The data mover is restic, pinned by digest, run as short-lived pods on
// the box: it encrypts on the box with the stack's repository key and
// writes to S3-compatible storage. The agent drives it (Ruling B4): it
// streams an app's dump from exec in the app's pod into restic's stdin, or
// starts a restic pod that reads the app's volumes, and reports what
// happened to the gateway.
//
// This package holds the target (where backups go), the repository key,
// the plan of items, the restic pod specs and the runner. It never prints
// a credential: Target.String names the bucket and endpoint only.
package backup

import (
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"
)

// Target is where a stack's backups go: one bucket (and an optional path
// in it) at an S3-compatible endpoint, with the access key that may write
// there.
type Target struct {
	Endpoint        string `yaml:"endpoint"`
	Bucket          string `yaml:"bucket"`
	Path            string `yaml:"path"`
	Region          string `yaml:"region"`
	AccessKeyID     string `yaml:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key"`
	// BucketLookup is how restic names the bucket: "path" (the default:
	// https://<endpoint>/<bucket>) or "dns" (https://<bucket>.<endpoint>).
	BucketLookup string `yaml:"bucket_lookup"`

	// insecure lets the endpoint be plain http, for the tests' fake S3
	// on 127.0.0.1 only.
	insecure bool
}

var (
	endpointRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*(:[0-9]{1,5})?$`)
	bucketRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
	regionRe    = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	accessKeyRe = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{8,128}$`)
)

// ParseTarget reads a target file's YAML and checks every field. The error
// never quotes the secret access key.
func ParseTarget(b []byte) (Target, error) {
	var t Target
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		// yaml errors can quote the offending line; give only the gist.
		return Target{}, errors.New("the target file is not valid YAML with the fields endpoint, bucket, path, region, access_key_id and secret_access_key")
	}
	if t.Region == "" {
		t.Region = "us-east-1"
	}
	return t, t.Check()
}

// Check checks every field of the target.
func (t Target) Check() error {
	switch {
	case strings.Contains(t.Endpoint, "://"):
		return errors.New("endpoint is the host name only, such as fra1.digitaloceanspaces.com, without https://")
	case !endpointRe.MatchString(t.Endpoint):
		return fmt.Errorf("endpoint %q is not a host name", t.Endpoint)
	case !bucketRe.MatchString(t.Bucket) || strings.Contains(t.Bucket, ".."):
		return fmt.Errorf("bucket %q is not a bucket name: 3 to 63 lower-case letters, digits, dots and dashes", t.Bucket)
	case t.Path != "" && (!prefixRe.MatchString(t.Path) || strings.Contains("/"+t.Path+"/", "/../") || strings.Contains("/"+t.Path+"/", "/./")):
		return fmt.Errorf("path %q must be folder names separated by /, with no leading or trailing /", t.Path)
	case !regionRe.MatchString(t.Region):
		return fmt.Errorf("region %q is not a region name", t.Region)
	case t.BucketLookup != "" && t.BucketLookup != "path" && t.BucketLookup != "dns":
		return fmt.Errorf("bucket_lookup %q is path or dns", t.BucketLookup)
	case t.BucketLookup == "dns" && (strings.Contains(t.Bucket, ".") || net.ParseIP(hostOnly(t.Endpoint)) != nil):
		return errors.New("bucket_lookup: dns needs an endpoint host name and a bucket name without dots")
	case !accessKeyRe.MatchString(t.AccessKeyID):
		return errors.New("access_key_id is missing or is not an access key id")
	case len(t.SecretAccessKey) < 8 || len(t.SecretAccessKey) > 256 || strings.ContainsAny(t.SecretAccessKey, " \t\r\n"):
		return errors.New("secret_access_key is missing or is not a secret key")
	}
	return nil
}

// ReadTargetFile reads and checks a target file. On Linux and macOS the
// file must be readable by its owner only (mode 0600 or stricter), since
// it holds a secret key.
func ReadTargetFile(path string) (Target, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Target{}, fmt.Errorf("could not read the target file: %w", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return Target{}, fmt.Errorf("the target file %s can be read by other users (mode %o); it holds a secret key, so make it private first: chmod 600 %s", path, st.Mode().Perm(), path)
	}
	if st.Size() > 64<<10 {
		return Target{}, errors.New("the target file is too big to be a target file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Target{}, fmt.Errorf("could not read the target file: %w", err)
	}
	return ParseTarget(b)
}

func (t Target) scheme() string {
	if t.insecure {
		return "http"
	}
	return "https"
}

// Repository is restic's name for the repository: s3:https://<endpoint>/<bucket>[/<path>].
func (t Target) Repository() string {
	r := "s3:" + t.scheme() + "://" + t.Endpoint + "/" + t.Bucket
	if t.Path != "" {
		r += "/" + t.Path
	}
	return r
}

// String describes the target in words, without any key.
func (t Target) String() string {
	s := "bucket " + t.Bucket
	if t.Path != "" {
		s += " (folder " + t.Path + ")"
	}
	return s + " at " + t.Endpoint
}

// GoString keeps %#v from printing the keys too.
func (t Target) GoString() string { return "backup.Target{" + t.String() + "}" }

// Secret keys of the backup Secret on the box. The names are restic's own
// environment variables, so a pod takes them as they are.
const (
	envRepository = "RESTIC_REPOSITORY"
	envPassword   = "RESTIC_PASSWORD"
	envAccessKey  = "AWS_ACCESS_KEY_ID"
	envSecretKey  = "AWS_SECRET_ACCESS_KEY"
	envRegion     = "AWS_DEFAULT_REGION"
	// Not read by restic: kept so the target can be read back whole.
	keyEndpoint = "endpoint"
	keyBucket   = "bucket"
	keyPath     = "path"
	keyLookup   = "bucket_lookup"
	// keyStack is the stack id the snapshots are kept under.
	keyStack = "stack_id"
)

// stackIDRe is a stack id: the install id the stack's backups were set up
// with, kept when the stack moves.
var stackIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// ValidStackID reports whether s is shaped like a stack id.
func ValidStackID(s string) bool { return stackIDRe.MatchString(s) }

// secretWithStack is the backup Secret's data with the stack id.
func (t Target) secretWithStack(repoKey, stackID string) map[string][]byte {
	d := t.SecretData(repoKey)
	d[keyStack] = []byte(stackID)
	return d
}

// secretKeys are the keys a restic pod takes from the Secret.
var secretKeys = []string{envRepository, envPassword, envAccessKey, envSecretKey, envRegion}

// SecretData is the backup Secret's data for this target and repository key.
func (t Target) SecretData(repoKey string) map[string][]byte {
	return map[string][]byte{
		envRepository: []byte(t.Repository()),
		envPassword:   []byte(repoKey),
		envAccessKey:  []byte(t.AccessKeyID),
		envSecretKey:  []byte(t.SecretAccessKey),
		envRegion:     []byte(t.Region),
		keyEndpoint:   []byte(t.Endpoint),
		keyBucket:     []byte(t.Bucket),
		keyPath:       []byte(t.Path),
		keyLookup:     []byte(t.BucketLookup),
	}
}

// TargetFromSecret reads a target and repository key back from the backup
// Secret's data.
func TargetFromSecret(data map[string][]byte) (Target, string, error) {
	t := Target{
		Endpoint: string(data[keyEndpoint]), Bucket: string(data[keyBucket]), Path: string(data[keyPath]), BucketLookup: string(data[keyLookup]),
		Region: string(data[envRegion]), AccessKeyID: string(data[envAccessKey]), SecretAccessKey: string(data[envSecretKey]),
	}
	if err := t.Check(); err != nil {
		return Target{}, "", fmt.Errorf("the backup settings on this box are damaged (%v); run hatchyard backup setup again", err)
	}
	key := string(data[envPassword])
	if !ValidRepoKey(key) {
		return Target{}, "", errors.New("the backup settings on this box hold no valid repository key; run hatchyard backup setup again with --key")
	}
	return t, key, nil
}

// hostOnly is the endpoint without its port.
func hostOnly(endpoint string) string {
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		return h
	}
	return endpoint
}

// lookup is restic's s3.bucket-lookup for this target: path unless the
// target asks for dns.
func (t Target) lookup() string {
	if t.BucketLookup == "dns" {
		return "dns"
	}
	return "path"
}
