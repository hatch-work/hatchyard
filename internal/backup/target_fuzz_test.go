package backup

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// FuzzParseTarget: a target file is typed by a person and holds a secret
// key. ParseTarget never panics, its error never quotes the secret, and a
// target it accepts passes Check with a secret of 8 to 256 bytes.
func FuzzParseTarget(f *testing.F) {
	for _, s := range []string{
		"endpoint: fra1.digitaloceanspaces.com\nbucket: my-backups\npath: hatchyard/prod\nregion: fra1\naccess_key_id: DO00ABCDEFGH\nsecret_access_key: sEcReTkEy1234567\n",
		"endpoint: https://x\nbucket: b\nsecret_access_key: sEcReTkEy1234567\n",
		"endpoint: s3.example.com\nbucket: a..b\naccess_key_id: AKIAABCDEFGH\nsecret_access_key: sEcReTkEy1234567\n",
		"endpoint: 10.0.0.1:9000\nbucket: b-1\nbucket_lookup: dns\naccess_key_id: AKIAABCDEFGH\nsecret_access_key: sEcReTkEy1234567\n",
		"secret_access_key: sEcReTkEy1234567\nunknown: 1\n", "", "[", "secret_access_key: [1]\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		tg, err := ParseTarget(b)
		if err != nil {
			var raw struct {
				Secret string `yaml:"secret_access_key"`
			}
			_ = yaml.Unmarshal(b, &raw)
			s := raw.Secret
			if len(s) >= 8 && strings.Contains(err.Error(), s) {
				for _, other := range []string{tg.Endpoint, tg.Bucket, tg.Path, tg.Region, tg.AccessKeyID, tg.BucketLookup} {
					if strings.Contains(other, s) {
						return // the same text is also another field's value
					}
				}
				var all map[string]any
				_ = yaml.Unmarshal(b, &all)
				for k, v := range all {
					if vs, ok := v.(string); k != "secret_access_key" && ok && strings.Contains(vs, s) {
						return
					}
				}
				t.Fatalf("the error quotes the secret: %v", err)
			}
			return
		}
		if err := tg.Check(); err != nil {
			t.Fatalf("accepted a target Check refuses: %v", err)
		}
		if n := len(tg.SecretAccessKey); n < 8 || n > 256 {
			t.Fatalf("accepted a %d-byte secret", n)
		}
	})
}
