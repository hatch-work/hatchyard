// Package upload turns a person's or an AI's upload of a website's files
// into a checked set of files: every path is a clean relative path, the
// caps hold, and what must never be committed is left out and listed.
//
// Two ways in:
//
//   - FromFiles: the files an AI sends over MCP (path, content and its
//     encoding), already in memory and bounded by the MCP message.
//   - ReadMultipart: a multipart/form-data body the console streams
//     through, a path part then a file part per file. The caps are checked
//     as it is read, never after, and nothing is written to disk.
//
// Archives are never expanded: a file that begins as a zip, gzip, tar,
// 7z, rar, bzip2 or xz archive does is skipped (ReasonArchive). Secret
// files (.env, keys and the like) are never kept (ReasonSecret); for a
// .env file only the names of its settings are reported, never a value.
// Git's folder, node_modules, __MACOSX and .DS_Store are dropped
// (ReasonIgnored). Every limit and list is in constants.go.
//
// No error ever quotes a file's content; errors name the path.
package upload

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"golang.org/x/text/unicode/norm"
)

// File is one file as an AI sends it: its path, its content, and the
// content's encoding, EncodingUTF8 (the default) or EncodingBase64.
type File struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Encoding string `json:"encoding,omitempty"`
	// Offset and More send a file in pieces, in an upload sent in parts
	// only (Stream): Offset is the bytes of the file sent before this
	// piece, and More is true on every piece but the last.
	Offset int64 `json:"offset,omitempty"`
	More   bool  `json:"more,omitempty"`
}

// Entry is one kept file.
type Entry struct {
	Path string
	Data []byte
}

// Skipped is one file, or one folder, left out of the upload, and why.
type Skipped = model.UploadSkipped

// Set is a checked upload.
type Set struct {
	// Files are the kept files, in path order.
	Files []Entry
	// Skipped are the files left out, in path order; never nil.
	Skipped []Skipped
	// EnvKeys are the names of the settings in the .env files that were
	// skipped, sorted; never their values.
	EnvKeys []string
	// Bytes is what the kept files hold together.
	Bytes int
}

// Has reports whether the set keeps a file at p.
func (s *Set) Has(p string) bool {
	_, ok := slices.BinarySearchFunc(s.Files, p, func(e Entry, p string) int { return strings.Compare(e.Path, p) })
	return ok
}

// Result is the set's answer once committed to repo as commit.
func (s *Set) Result(repo, commit string) model.UploadResult {
	return model.UploadResult{Repo: repo, Commit: commit, Files: len(s.Files), Skipped: s.Skipped, EnvKeys: s.EnvKeys}
}

// Show is a path as an error names it: as it is when it is plain text,
// else quoted, and cut short when long.
func Show(p string) string {
	if len(p) > ShowPathMax {
		p = p[:ShowPathMax]
		for !utf8.ValidString(p) && len(p) > 0 {
			p = p[:len(p)-1]
		}
		p += "..."
	}
	if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '"' }) {
		return strconv.Quote(p)
	}
	return p
}

var driveRe = regexp.MustCompile(`^[A-Za-z]:`)

// CheckPath refuses a path that is not a clean relative path with forward
// slashes: no leading /, no drive letter, no backslash, no .. or . part,
// no empty part, no control character, at most MaxPathBytes long and
// MaxDepth parts deep.
func CheckPath(p string) error {
	switch {
	case p == "":
		return errors.New("a file has an empty path")
	case !utf8.ValidString(p):
		return fmt.Errorf("%s: the path is not valid UTF-8 text", Show(p))
	case strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return fmt.Errorf("%s: the path holds a control character", Show(p))
	case len(p) > MaxPathBytes:
		return fmt.Errorf("%s: the path is longer than %d bytes", Show(p), MaxPathBytes)
	case strings.Contains(p, `\`):
		return fmt.Errorf("%s: the path holds a backslash; use / between folders", Show(p))
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("%s: the path must be relative, without a leading /", Show(p))
	case driveRe.MatchString(p):
		return fmt.Errorf("%s: the path must be relative, without a drive letter", Show(p))
	}
	parts := strings.Split(p, "/")
	if len(parts) > MaxDepth {
		return fmt.Errorf("%s: the path is more than %d parts deep", Show(p), MaxDepth)
	}
	for _, s := range parts {
		switch {
		case s == "":
			return fmt.Errorf("%s: the path has an empty part (// or a / at an end)", Show(p))
		case s == "." || s == "..":
			return fmt.Errorf("%s: the path may not hold . or .. parts", Show(p))
		case strings.HasSuffix(s, ".") || strings.HasSuffix(s, " "):
			return fmt.Errorf("%s: a file or folder name may not end in a dot or a space, which Git refuses; rename it", Show(p))
		case shortNameRe.MatchString(s):
			return fmt.Errorf("%s: %s looks like a Windows short name (such as GIT~1), which Git refuses; rename it", Show(p), Show(s))
		case gitStreamRe.MatchString(s):
			return fmt.Errorf("%s: %s is another name for Git's own folder, which Git refuses; leave it out", Show(p), Show(s))
		}
	}
	return nil
}

// shortNameRe matches a Windows 8.3 short name, such as GIT~1 or
// PROGRA~2.TXT; gitStreamRe a name Windows reads as Git's folder, such as
// .git::$INDEX_ALLOCATION. Git refuses both (core.protectNTFS).
var (
	shortNameRe = regexp.MustCompile(`^[^~]{0,6}~[0-9]+(\.[^.]{0,3})?$`)
	gitStreamRe = regexp.MustCompile(`(?i)^\.git:`)
)

// sameKey is the key two paths that are the same file on a computer that
// ignores case and Unicode's composed and decomposed forms share.
func sameKey(p string) string { return strings.ToLower(norm.NFC.String(p)) }

// hasFold reports whether list holds s, in any case.
func hasFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(x string) bool { return strings.EqualFold(x, s) })
}

// Folders yields the folders p is in, outermost first: a/b/c.txt gives a,
// then a/b.
func Folders(p string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := range len(p) {
			if p[i] == '/' && !yield(p[:i]) {
				return
			}
		}
	}
}

// baseName is the last part of a path.
func baseName(p string) string { return p[strings.LastIndex(p, "/")+1:] }

// ignoredPart is the ignored part of p: up to and including an ignored
// folder (with a / at its end), or the whole path for an ignored file. ok
// is false when p is not ignored.
func ignoredPart(p string) (part string, ok bool) {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		switch {
		case !hasFold(IgnoredNames, s):
		case i < len(parts)-1:
			return strings.Join(parts[:i+1], "/") + "/", true
		default:
			return p, true
		}
	}
	return "", false
}

// Ignored reports whether the file at path is dropped from an upload: one
// of its parts is one of IgnoredNames, in any case.
func Ignored(path string) bool {
	_, ok := ignoredPart(path)
	return ok
}

// IgnoredEntry is how a skipped list names the ignored file at path: its
// ignored folder, with a / at its end (node_modules/), or the file itself
// (.DS_Store). ok is false when path is not ignored.
func IgnoredEntry(path string) (entry string, ok bool) { return ignoredPart(path) }

// isEnvFile reports whether the file at p is a .env file or a variant.
func isEnvFile(p string) bool {
	name := strings.ToLower(baseName(p))
	return hasFold(EnvFileNames, name) || strings.HasSuffix(name, EnvFileSuffix) || hasPrefixFold(EnvFilePrefixes, name)
}

// hasPrefixFold reports whether name, lower case, begins with one of
// list, in any case.
func hasPrefixFold(list []string, name string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.HasPrefix(name, strings.ToLower(s)) })
}

// IsSecret reports whether the file at p must never be committed: a .env
// file, or a name SecretNames, SecretPrefixes (but not a public key) or
// SecretSuffixes match.
func IsSecret(p string) bool {
	name := strings.ToLower(baseName(p))
	return isEnvFile(p) || hasFold(SecretNames, name) ||
		hasPrefixFold(SecretPrefixes, name) && !strings.HasSuffix(name, PublicKeySuffix) ||
		slices.ContainsFunc(SecretSuffixes, func(s string) bool { return strings.HasSuffix(name, strings.ToLower(s)) }) ||
		slices.ContainsFunc(SecretFolderFiles, func(s string) bool {
			lp, s := strings.ToLower(p), strings.ToLower(s)
			return lp == s || strings.HasSuffix(lp, "/"+s)
		})
}

// SecretPatterns are the names IsSecret matches, as the docs and the
// tools' descriptions write them: .env, .env.*, *.env, id_rsa*, *.pem.
func SecretPatterns() []string {
	out := slices.Clone(EnvFileNames)
	for _, p := range EnvFilePrefixes {
		out = append(out, p+"*")
	}
	out = append(out, "*"+EnvFileSuffix)
	for _, p := range SecretPrefixes {
		out = append(out, p+"*")
	}
	for _, s := range SecretSuffixes {
		out = append(out, "*"+s)
	}
	out = append(out, SecretNames...)
	return append(out, SecretFolderFiles...)
}

// IsArchive reports whether data begins as an archive does
// (ArchiveMagic, Bzip2Magic and a block size, or TarMagic at
// TarMagicOffset).
func IsArchive(data []byte) bool {
	if slices.ContainsFunc(ArchiveMagic, func(m []byte) bool { return bytes.HasPrefix(data, m) }) {
		return true
	}
	if n := len(Bzip2Magic); len(data) > n && bytes.HasPrefix(data, []byte(Bzip2Magic)) && data[n] >= '1' && data[n] <= '9' {
		return true
	}
	end := TarMagicOffset + len(TarMagic)
	return len(data) >= end && string(data[TarMagicOffset:end]) == TarMagic
}

var envKeyRe = regexp.MustCompile(`^(?:export[ \t]+)?([A-Za-z_][A-Za-z0-9_]{0,` + strconv.Itoa(MaxEnvKeyLen-1) + `})[ \t]*=`)

// utf8BOM is the byte order mark some editors put at the start of a file.
var utf8BOM = []byte("\xef\xbb\xbf")

// envKeys adds the setting names of a .env file to keys: lines of the
// form KEY=... or KEY = ... (after an optional export), nothing else, as
// the console's paste box (static/env.js, parseDotenv) reads them. A byte
// order mark at the start of the file is not part of the first name.
// Values are never kept.
func envKeys(data []byte, keys map[string]bool) {
	data = bytes.TrimPrefix(data, utf8BOM)
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(keys) >= MaxEnvKeys {
			return
		}
		if m := envKeyRe.FindSubmatch(bytes.TrimLeft(line, " \t")); m != nil {
			keys[string(m[1])] = true
		}
	}
}

// mb is a size in whole MB (MiB).
func mb(n int) string { return strconv.Itoa(n>>20) + " MB" }

// tooBig is the refusal of a file over MaxFileBytes.
func tooBig(p string) error {
	return fmt.Errorf("%s is over %s; a file may be at most %s", Show(p), mb(MaxFileBytes), mb(MaxFileBytes))
}

// builder collects an upload as it comes, checking each file as it is
// added.
type builder struct {
	files   []Entry
	skipped []Skipped
	envKeys map[string]bool
	// lower maps every counted path, lower case, to the path, for the
	// duplicate check.
	lower map[string]string
	// ignored are the ignored entries listed already.
	ignored map[string]bool
	total   int
	// sizes are the kept files' sizes, by path, for a Stream, whose
	// entries hold no bytes.
	sizes map[string]int
}

func newBuilder() *builder {
	return &builder{envKeys: map[string]bool{}, lower: map[string]string{}, ignored: map[string]bool{}, sizes: map[string]int{}}
}

// begin checks a new file's path before its content is read: the path
// rules, duplicates and the count. ignored says the file is dropped: its
// content is not read into the set.
func (b *builder) begin(p string) (ignored bool, err error) {
	if err := CheckPath(p); err != nil {
		return false, err
	}
	if part, ok := ignoredPart(p); ok {
		if !b.ignored[part] {
			b.ignored[part] = true
			b.skip(part, ReasonIgnored)
		}
		return true, nil
	}
	low := sameKey(p)
	if prev, ok := b.lower[low]; ok {
		if prev == p {
			return false, fmt.Errorf("%s: the file is in the upload twice", Show(p))
		}
		return false, fmt.Errorf("%s: %s is in the upload too, and the two differ only by upper and lower case or by how an accent is written; keep one", Show(p), Show(prev))
	}
	if len(b.lower) >= MaxFiles {
		return false, fmt.Errorf("%s: an upload may hold at most %d files", Show(p), MaxFiles)
	}
	b.lower[low] = p
	return false, nil
}

// add takes a file's content once begin accepted its path and the
// content is within MaxFileBytes.
func (b *builder) add(p string, data []byte) error {
	switch {
	case IsSecret(p):
		if isEnvFile(p) {
			envKeys(data, b.envKeys)
		}
		b.skip(p, ReasonSecret)
		return nil
	case IsArchive(data):
		b.skip(p, ReasonArchive)
		return nil
	case b.total+len(data) > MaxTotalBytes:
		return fmt.Errorf("%s: with it the files come to more than %s; an upload may hold at most %s in all", Show(p), mb(MaxTotalBytes), mb(MaxTotalBytes))
	}
	b.total += len(data)
	b.files = append(b.files, Entry{Path: p, Data: data})
	return nil
}

func (b *builder) skip(p, reason string) {
	if len(b.skipped) < MaxSkipped {
		b.skipped = append(b.skipped, Skipped{Path: p, Reason: reason})
	}
}

// finish strips a common top folder when strip is set, sorts, and refuses
// an upload with nothing to keep.
func (b *builder) finish(strip bool) (*Set, error) {
	if strip {
		b.stripTop()
	}
	sort.Slice(b.files, func(i, j int) bool { return b.files[i].Path < b.files[j].Path })
	sortSkipped(b.skipped)
	s := &Set{Files: b.files, Skipped: b.skipped, Bytes: b.total}
	for _, f := range s.Files {
		for dir := range Folders(f.Path) {
			if s.Has(dir) {
				return nil, fmt.Errorf("%s is a file in the upload, and a folder of %s too; one name cannot be both, so rename one", Show(dir), Show(f.Path))
			}
		}
	}
	if s.Skipped == nil {
		s.Skipped = []Skipped{}
	}
	for k := range b.envKeys {
		s.EnvKeys = append(s.EnvKeys, k)
	}
	sort.Strings(s.EnvKeys)
	switch {
	case len(s.Files) > 0:
		return s, nil
	case len(s.Skipped) > 0:
		return nil, errors.New("the upload has no files to publish: every file in it was skipped (secret files, archives, and folders such as .git and node_modules are never published)")
	}
	return nil, errors.New("the upload has no files")
}

// stripTop takes off a top folder every path shares, as a folder picked
// in a browser arrives: site/index.html becomes index.html.
func (b *builder) stripTop() {
	top := ""
	for _, p := range b.allPaths() {
		first, rest, ok := strings.Cut(p, "/")
		if !ok || rest == "" || top != "" && first != top {
			return
		}
		top = first
	}
	if top == "" {
		return
	}
	for i := range b.files {
		b.files[i].Path = strings.TrimPrefix(b.files[i].Path, top+"/")
	}
	for i := range b.skipped {
		b.skipped[i].Path = strings.TrimPrefix(b.skipped[i].Path, top+"/")
	}
}

func (b *builder) allPaths() []string {
	out := make([]string, 0, len(b.files)+len(b.skipped))
	for _, f := range b.files {
		out = append(out, f.Path)
	}
	for _, s := range b.skipped {
		out = append(out, s.Path)
	}
	return out
}

// decode is a file's content as bytes, refused over MaxFileBytes before
// it is decoded.
func decode(f File) ([]byte, error) {
	switch strings.ToLower(f.Encoding) {
	case "", EncodingUTF8:
		if len(f.Content) > MaxFileBytes {
			return nil, tooBig(f.Path)
		}
		return []byte(f.Content), nil
	case EncodingBase64:
		if base64.StdEncoding.DecodedLen(len(f.Content)) > MaxFileBytes+2 {
			return nil, tooBig(f.Path)
		}
		d, err := base64.StdEncoding.DecodeString(f.Content)
		if err != nil {
			return nil, fmt.Errorf("%s: the content is not valid base64", Show(f.Path))
		}
		if len(d) > MaxFileBytes {
			return nil, tooBig(f.Path)
		}
		return d, nil
	}
	return nil, fmt.Errorf("%s: the encoding must be %s or %s", Show(f.Path), EncodingUTF8, EncodingBase64)
}

// FromFiles checks the files an AI sends. Paths are taken as they are: no
// top folder is stripped.
func FromFiles(in []File) (*Set, error) {
	if len(in) == 0 {
		return nil, errors.New("files is empty: give at least one file")
	}
	b := newBuilder()
	for _, f := range in {
		if f.Offset != 0 || f.More {
			return nil, fmt.Errorf("%s: offset and more send a file in pieces, which only sites.upload_part takes; send the whole file here", Show(f.Path))
		}
		ignored, err := b.begin(f.Path)
		if err != nil {
			return nil, err
		}
		if ignored {
			continue
		}
		data, err := decode(f)
		if err != nil {
			return nil, err
		}
		if err := b.add(f.Path, data); err != nil {
			return nil, err
		}
	}
	return b.finish(false)
}
