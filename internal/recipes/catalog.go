package recipes

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var constraintRe = regexp.MustCompile(`(>=|<=|>|<|=)?\s*v?(\d+(?:\.\d+){0,2})`)

// CheckCatalog checks what one recipe cannot check alone: every required
// recipe exists, its version matches, the exports read with ${dep...} exist,
// and requires has no cycle.
func CheckCatalog(all map[string]*Recipe) Violations {
	var vs Violations
	names := sortedKeys(all)
	for _, name := range names {
		r := all[name]
		for i, q := range r.Requires {
			line := r.line("requires", strconv.Itoa(i), "recipe")
			dep, ok := all[q.Recipe]
			if !ok {
				vs = append(vs, Violation{r.file, line, RuleRequiresUnknown, fmt.Sprintf("%s requires %s, which is not a recipe in the registry", r.Name, q.Recipe)})
				continue
			}
			if q.Version != "" && !satisfies(dep.Version, q.Version) {
				vs = append(vs, Violation{r.file, r.line("requires", strconv.Itoa(i), "version"), RuleRequiresVersion,
					fmt.Sprintf("%s requires %s %s, but the registry has %s", r.Name, q.Recipe, q.Version, dep.Version)})
			}
		}
		for _, f := range r.refFields() {
			refs, _ := refsOf(f.text)
			for _, ref := range refs {
				if ref.Kind != "dep" {
					continue
				}
				q, ok := r.require(ref.Path[0])
				if !ok {
					continue
				}
				if dep, ok := all[q.Recipe]; ok {
					if _, ok := dep.Exports[ref.Path[1]]; !ok {
						vs = append(vs, Violation{r.file, r.line(f.loc...), RuleDepExport,
							fmt.Sprintf("%s reads %s, but %s exports only %s", f.where, ref, q.Recipe, strings.Join(sortedKeys(dep.Exports), ", "))})
					}
				}
			}
		}
	}
	// Cycles: depth-first, reporting each cycle once at its first recipe.
	state := map[string]int{} // 0 new, 1 on the path, 2 done
	var stack []string
	var visit func(n string)
	visit = func(n string) {
		state[n] = 1
		stack = append(stack, n)
		r := all[n]
		for i, q := range r.Requires {
			if _, ok := all[q.Recipe]; !ok || q.Recipe == n {
				continue
			}
			switch state[q.Recipe] {
			case 0:
				visit(q.Recipe)
			case 1:
				start := 0
				for j, s := range stack {
					if s == q.Recipe {
						start = j
					}
				}
				cycle := append(append([]string{}, stack[start:]...), q.Recipe)
				vs = append(vs, Violation{r.file, r.line("requires", strconv.Itoa(i), "recipe"), RuleRequiresCycle,
					"requires go round in a circle: " + strings.Join(cycle, " -> ")})
			}
		}
		stack = stack[:len(stack)-1]
		state[n] = 2
	}
	for _, n := range names {
		if state[n] == 0 {
			visit(n)
		}
	}
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].File != vs[j].File {
			return vs[i].File < vs[j].File
		}
		return vs[i].Line < vs[j].Line
	})
	return vs
}

// DepExports lists, per requires alias, the exports the recipe reads with
// ${dep.<alias>.<export>}, sorted. Tools use it to fill placeholders.
func (r *Recipe) DepExports() map[string][]string {
	seen := map[string]bool{}
	out := map[string][]string{}
	for _, f := range r.refFields() {
		refs, _ := refsOf(f.text)
		for _, ref := range refs {
			if ref.Kind == "dep" && !seen[ref.String()] {
				seen[ref.String()] = true
				out[ref.Path[0]] = append(out[ref.Path[0]], ref.Path[1])
			}
		}
	}
	for _, v := range out {
		sort.Strings(v)
	}
	return out
}

// Satisfies reports whether version meets every constraint, such as
// ">=16 <18", the way requires.version is checked. Stack templates use it
// for their recipe components.
func Satisfies(version, constraints string) bool { return satisfies(version, constraints) }

// satisfies reports whether version meets every constraint, comparing
// dotted numbers; a missing part counts as 0. A version that is not
// numeric satisfies nothing.
func satisfies(version, constraints string) bool {
	v, ok := parseVersion(version)
	if !ok {
		return false
	}
	for _, m := range constraintRe.FindAllStringSubmatch(constraints, -1) {
		want, _ := parseVersion(m[2])
		c := compareVersions(v, want)
		var good bool
		switch m[1] {
		case ">=":
			good = c >= 0
		case "<=":
			good = c <= 0
		case ">":
			good = c > 0
		case "<":
			good = c < 0
		default:
			// "=16" or "16" means the 16 line: 16.x.y.
			good = prefixEqual(v, want, strings.Count(m[2], ".")+1)
		}
		if !good {
			return false
		}
	}
	return true
}

// ParseVersion reads a version as up to three dotted numbers, such as
// 17.12 or v2.5.13, the way requires.version is compared; a missing part
// counts as 0 and anything after - or + is ignored. ok is false for a
// version that is not numeric.
func ParseVersion(s string) (v [3]int, ok bool) { return parseVersion(s) }

// CompareVersions is -1, 0 or 1 as a is older than, the same as or newer
// than b.
func CompareVersions(a, b [3]int) int { return compareVersions(a, b) }

// CompareRevision is the catalog's order of recipe revisions (section 2.7
// of docs/specs/2026-12-08-hatchyard-catalog.md): 1 when version a at
// revision ra is newer than version b at revision rb, 0 when they are the
// same, -1 when older. Versions are compared as up to three dotted
// numbers, then revisions. Versions that are not both numbers are the
// same only when equal; otherwise a counts as newer.
func CompareRevision(a string, ra int, b string, rb int) int {
	va, okA := parseVersion(a)
	vb, okB := parseVersion(b)
	switch {
	case okA && okB:
		if c := compareVersions(va, vb); c != 0 {
			return c
		}
	case a != b:
		return 1
	}
	switch {
	case ra > rb:
		return 1
	case ra < rb:
		return -1
	}
	return 0
}

func parseVersion(s string) ([3]int, bool) {
	var out [3]int
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func compareVersions(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func prefixEqual(a, b [3]int, n int) bool {
	for i := 0; i < n && i < 3; i++ {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
