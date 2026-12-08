package bump

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// span is a byte range of a file, holding either a tag or a digest.
type span struct {
	start, end int
	digest     bool
}

// pin is where one image is pinned in a file: its tag and digest, and
// every place they are written.
type pin struct {
	tag, digest string
	spans       []span
}

var (
	// fullRef is an image written whole: name:tag@sha256:digest, as in a
	// recipe's source.image, a manifest's image: or a Dockerfile's FROM.
	fullRef = regexp.MustCompile(`([A-Za-z0-9][A-Za-z0-9._/-]*):([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})@(sha256:[0-9a-f]{64})`)
	// tagLine and digestLine are a Helm values file's split form:
	// repository:, tag: (perhaps with @sha256:... in it) and digest:.
	tagLine    = regexp.MustCompile(`(?m)^[ \t]*tag:[ \t]*["']?([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})(?:@(sha256:[0-9a-f]{64}))?["']?[ \t]*(?:#.*)?$`)
	digestLine = regexp.MustCompile(`(?m)^[ \t]*digest:[ \t]*["']?(sha256:[0-9a-f]{64})["']?[ \t]*(?:#.*)?$`)
	repoLine   = regexp.MustCompile(`(?m)^[ \t]*repository:[ \t]*["']?([A-Za-z0-9._/-]+)["']?`)
)

// sameRepo reports whether the written image name names image (registry
// and repository).
func sameRepo(written, image string) bool {
	h1, r1, _ := templates.SplitImage(written)
	h2, r2, _ := templates.SplitImage(image)
	return h1 == h2 && r1 == r2
}

// locate finds where image is pinned in data, a file named file. want is
// the tag the file must pin for the entry's current version; a file that
// pins another tag is an error, since the update block or the file is
// then wrong.
func locate(data []byte, file, image, want string) (pin, error) {
	var p pin
	for _, m := range fullRef.FindAllSubmatchIndex(data, -1) {
		name, tag, digest := string(data[m[2]:m[3]]), string(data[m[4]:m[5]]), string(data[m[6]:m[7]])
		if !sameRepo(name+":"+tag, image) {
			continue
		}
		if p.tag != "" && (p.tag != tag || p.digest != digest) {
			return pin{}, fmt.Errorf("%s pins %s twice, at %s and %s; pin it once, or at the same tag and digest", file, image, p.tag, tag)
		}
		p.tag, p.digest = tag, digest
		p.spans = append(p.spans, span{m[4], m[5], false}, span{m[6], m[7], true})
	}
	if p.tag == "" {
		var err error
		if p, err = locateSplit(data, file, image, want); err != nil {
			return pin{}, err
		}
	}
	if p.tag != want {
		return pin{}, fmt.Errorf("%s pins %s at tag %s, but the entry's version makes tag %s; fix the file or the update block", file, image, p.tag, want)
	}
	return p, nil
}

// locateSplit finds a Helm values file's repository:, tag: and digest:.
func locateSplit(data []byte, file, image, want string) (pin, error) {
	_, repo, _ := templates.SplitImage(image)
	named := false
	for _, m := range repoLine.FindAllSubmatch(data, -1) {
		v := string(m[1])
		if v == repo || sameRepo(v, image) || "library/"+v == repo {
			named = true
		}
	}
	if !named {
		return pin{}, fmt.Errorf("%s does not pin %s: no %s:<tag>@sha256:<digest>, and no repository: line naming it", file, image, image)
	}
	tags := tagLine.FindAllSubmatchIndex(data, -1)
	var m []int
	switch {
	case len(tags) == 0:
		return pin{}, fmt.Errorf("%s names %s but has no tag: line", file, image)
	case len(tags) == 1:
		m = tags[0]
	default:
		for _, t := range tags {
			if string(data[t[2]:t[3]]) == want {
				if m != nil {
					return pin{}, fmt.Errorf("%s has more than one tag: %s line; the bot cannot tell which is %s", file, want, image)
				}
				m = t
			}
		}
		if m == nil {
			return pin{}, fmt.Errorf("%s has several tag: lines and none is %s, the tag the entry's version makes", file, want)
		}
	}
	p := pin{tag: string(data[m[2]:m[3]])}
	p.spans = append(p.spans, span{m[2], m[3], false})
	if m[4] >= 0 {
		p.digest = string(data[m[4]:m[5]])
		p.spans = append(p.spans, span{m[4], m[5], true})
		return p, nil
	}
	ds := digestLine.FindAllSubmatchIndex(data, -1)
	if len(ds) != 1 {
		return pin{}, fmt.Errorf("%s pins %s at tag %s with no single digest: line; pin it by digest", file, image, p.tag)
	}
	p.digest = string(data[ds[0][2]:ds[0][3]])
	p.spans = append(p.spans, span{ds[0][2], ds[0][3], true})
	return p, nil
}

// repin writes tag and digest over every place p names them.
func repin(data []byte, p pin, tag, digest string) []byte {
	spans := append([]span(nil), p.spans...)
	sort.Slice(spans, func(i, j int) bool { return spans[i].start > spans[j].start })
	out := append([]byte(nil), data...)
	for _, s := range spans {
		v := tag
		if s.digest {
			v = digest
		}
		out = append(out[:s.start], append([]byte(v), out[s.end:]...)...)
	}
	return out
}

var numberLike = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// setScalar rewrites the scalar at path (mapping keys from the document's
// root) to value, keeping the rest of the file, comments included, as it
// is. A quoted value stays quoted the same way; a plain value that YAML
// would read as a number is quoted unless number is true.
func setScalar(data []byte, value string, number bool, path ...string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, fmt.Errorf("the file is empty")
	}
	n := doc.Content[0]
	for _, key := range path {
		if n.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s is not a mapping", strings.Join(path, "."))
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				next = n.Content[i+1]
			}
		}
		if next == nil {
			return nil, fmt.Errorf("the file has no %s", strings.Join(path, "."))
		}
		n = next
	}
	if n.Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("%s is not a single value", strings.Join(path, "."))
	}
	start := lineStart(data, n.Line)
	if start < 0 {
		return nil, fmt.Errorf("%s: line %d is past the end of the file", strings.Join(path, "."), n.Line)
	}
	// yaml.v3 counts columns in characters; the keys before a value are
	// ASCII in every manifest, but walk runes to be safe.
	off := start
	for col := 1; col < n.Column && off < len(data); col++ {
		_, size := utf8.DecodeRune(data[off:])
		off += size
	}
	end := off
	var text string
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0, n.Style&yaml.SingleQuotedStyle != 0:
		q := data[off]
		i := bytes.IndexByte(data[off+1:], q)
		if i < 0 {
			return nil, fmt.Errorf("%s: no closing quote", strings.Join(path, "."))
		}
		end = off + 1 + i + 1
		text = string(q) + value + string(q)
	case n.Style == 0:
		for end < len(data) && data[end] != '\n' && data[end] != '\r' && data[end] != ' ' && data[end] != '\t' {
			end++
		}
		text = value
		if !number && numberLike.MatchString(value) {
			text = `"` + value + `"`
		}
	default:
		return nil, fmt.Errorf("%s is written in a style the bot does not edit; write it on one line", strings.Join(path, "."))
	}
	if string(data[off:end]) == text {
		return data, nil
	}
	out := append([]byte(nil), data[:off]...)
	out = append(out, text...)
	return append(out, data[end:]...), nil
}

// dropKey removes the key at path (mapping keys from the document's root)
// and its value, whatever their style, keeping the rest of the file as it
// is. ok is false when the file has no such key. The value ends at the
// first later line that is blank or indented no deeper than the key.
func dropKey(data []byte, path ...string) (out []byte, ok bool, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false, err
	}
	if len(doc.Content) == 0 {
		return data, false, nil
	}
	n := doc.Content[0]
	var key *yaml.Node
	for _, k := range path {
		if n.Kind != yaml.MappingNode {
			return data, false, nil
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == k {
				key, next = n.Content[i], n.Content[i+1]
			}
		}
		if next == nil {
			return data, false, nil
		}
		n = next
	}
	if key == nil || key.Column < 1 {
		return data, false, nil
	}
	start := lineStart(data, key.Line)
	if start < 0 {
		return nil, false, fmt.Errorf("%s: line %d is past the end of the file", strings.Join(path, "."), key.Line)
	}
	if strings.TrimSpace(string(data[start:start+key.Column-1])) != "" {
		return nil, false, fmt.Errorf("%s is not on a line of its own; write it in block style", strings.Join(path, "."))
	}
	end := start
	first := true
	for end < len(data) {
		i := bytes.IndexByte(data[end:], '\n')
		next := len(data)
		if i >= 0 {
			next = end + i + 1
		}
		line := strings.TrimRight(string(data[end:next]), "\r\n")
		trimmed := strings.TrimLeft(line, " ")
		if !first && (trimmed == "" || len(line)-len(trimmed) <= key.Column-1) {
			break
		}
		first = false
		end = next
	}
	out = append([]byte(nil), data[:start]...)
	return append(out, data[end:]...), true, nil
}

func lineStart(data []byte, line int) int {
	off := 0
	for l := 1; l < line; l++ {
		i := bytes.IndexByte(data[off:], '\n')
		if i < 0 {
			return -1
		}
		off += i + 1
	}
	return off
}

// mentions lists the lines of data that still name old, for the summary:
// a comment such as "the chart ships 1.22.6" that a person should update.
func mentions(data []byte, old string) []int {
	var lines []int
	re := regexp.MustCompile(`(^|[^0-9.])` + regexp.QuoteMeta(old) + `($|[^0-9])`)
	for i, l := range strings.Split(string(data), "\n") {
		if re.MatchString(l) {
			lines = append(lines, i+1)
		}
	}
	return lines
}
