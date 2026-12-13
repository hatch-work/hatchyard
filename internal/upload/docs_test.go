package upload

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// The docs say the caps and lists this package enforces.
func TestDocsSayTheCaps(t *testing.T) {
	for _, doc := range []string{"../../docs/connect-your-ai.md", "../../templates/website/README.md"} {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		want := []string{
			fmt.Sprintf("%d files", MaxFiles), fmt.Sprintf("%d MB a file", MaxFileBytes>>20), fmt.Sprintf("%d MB in all", MaxTotalBytes>>20),
			fmt.Sprintf("%d bytes", MaxPathBytes), fmt.Sprintf("%d levels deep", MaxDepth), EnvFile, EnvFilePrefix,
		}
		want = append(want, IgnoredNames...)
		want = append(want, SecretNames...)
		for _, p := range SecretPrefixes {
			want = append(want, p+"*")
		}
		for _, s := range SecretSuffixes {
			want = append(want, "*"+s)
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s does not say %q", doc, w)
			}
		}
	}
}
