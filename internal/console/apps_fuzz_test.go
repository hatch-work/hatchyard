package console

import "testing"

// FuzzParseAppRef: a vault reference is accepted only when it is exactly
// what appRef writes for two install IDs, so it splits back to itself.
func FuzzParseAppRef(f *testing.F) {
	const id = "0123456789abcdef0123456789abcdef"
	for _, s := range []string{appRef(id, id), "stack/" + id + "/app/" + id + "/app/" + id, "stack//app/", "stack/x/app/y", "", "stack/" + id + "/app/" + id + "\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ref string) {
		stack, app, ok := parseAppRef(ref)
		if !ok {
			return
		}
		if !isInstallID(stack) || !isInstallID(app) || appRef(stack, app) != ref {
			t.Fatalf("parseAppRef(%q) = %q %q", ref, stack, app)
		}
	})
}
