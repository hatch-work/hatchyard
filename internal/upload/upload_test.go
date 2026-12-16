package upload

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestCheckPath(t *testing.T) {
	deep := strings.Repeat("a/", MaxDepth-1) + "f"
	good := []string{"index.html", "assets/app.css", "a b/c-d_e.f", "deploy/x.yaml", deep, strings.Repeat("x", MaxPathBytes), "ünï/çødé.html",
		"file~1.backup", "a~b.html", ".gitignore", ".github/workflows/x.yml"}
	for _, p := range good {
		if err := CheckPath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	bad := map[string]string{
		"":                                  "empty path",
		"/etc/passwd":                       "leading /",
		"C:/site/index.html":                "drive letter",
		"c:index.html":                      "drive letter",
		`assets\app.css`:                    "backslash",
		"../index.html":                     ". or ..",
		"a/../../b":                         ". or ..",
		"./index.html":                      ". or ..",
		"a//b":                              "empty part",
		"a/":                                "empty part",
		"a\x00b":                            "control character",
		"a\nb":                              "control character",
		"a\x7fb":                            "control character",
		"\xff\xfe":                          "not valid UTF-8",
		strings.Repeat("x", MaxPathBytes+1): "longer than",
		deep + "/g":                         "deep",
		"index.html.":                       "end in a dot",
		"about /index.html":                 "end in a dot or a space",
		"GIT~1/config":                      "short name",
		"a/PROGRA~2.TXT":                    "short name",
		".git::$INDEX_ALLOCATION/x":         "Git's own folder",
		".GIT:stream":                       "Git's own folder",
	}
	for p, want := range bad {
		err := CheckPath(p)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", p, err, want)
		}
	}
}

func TestErrorsNamePathNeverContent(t *testing.T) {
	secret := "s3cr3t-content-value"
	_, err := FromFiles([]File{{Path: "a.html", Content: secret}, {Path: "A.html", Content: secret}})
	if err == nil || !strings.HasPrefix(err.Error(), "A.html: a.html") || strings.Contains(err.Error(), secret) {
		t.Fatalf("case duplicate: %v", err)
	}
	_, err = FromFiles([]File{{Path: "x.png", Content: secret + "!!", Encoding: EncodingBase64}})
	if err == nil || !strings.HasPrefix(err.Error(), "x.png: ") || strings.Contains(err.Error(), secret) {
		t.Fatalf("bad base64: %v", err)
	}
}

func TestIgnored(t *testing.T) {
	for _, p := range []string{".git/HEAD", "a/.GIT/config", "node_modules/x.js", "s/__MACOSX/._a", ".DS_Store", "a/.ds_store", "a/.DS_Store/b"} {
		if !Ignored(p) {
			t.Errorf("%s is not ignored", p)
		}
	}
	for _, p := range []string{"index.html", ".gitignore", "git/x", "my_node_modules/x", "a.DS_Store"} {
		if Ignored(p) {
			t.Errorf("%s is ignored", p)
		}
	}
}

func TestFromFilesDuplicates(t *testing.T) {
	if _, err := FromFiles([]File{{Path: "a.html"}, {Path: "a.html"}}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("exact duplicate: %v", err)
	}
	if _, err := FromFiles([]File{{Path: "Dir/a.html"}, {Path: "dir/A.HTML"}}); err == nil || !strings.Contains(err.Error(), "case") {
		t.Fatalf("case duplicate: %v", err)
	}
	// é composed (U+00E9) and decomposed (e + U+0301) are one file on a Mac.
	if _, err := FromFiles([]File{{Path: "café.html"}, {Path: "café.html"}}); err == nil || !strings.Contains(err.Error(), "accent") {
		t.Fatalf("NFC duplicate: %v", err)
	}
}

// One name cannot be a file and a folder in the same upload.
func TestFromFilesFileAndFolder(t *testing.T) {
	for _, files := range [][]File{
		{{Path: "about", Content: "x"}, {Path: "about/index.html", Content: "y"}},
		{{Path: "a/b/c.html", Content: "x"}, {Path: "a/b", Content: "y"}},
	} {
		if _, err := FromFiles(files); err == nil || !strings.Contains(err.Error(), "a file in the upload, and a folder") {
			t.Errorf("%v: %v", files, err)
		}
	}
	if _, err := FromFiles([]File{{Path: "about.html", Content: "x"}, {Path: "about/index.html", Content: "y"}}); err != nil {
		t.Fatal(err)
	}
	if got := slices.Collect(Folders("a/b/c.txt")); !slices.Equal(got, []string{"a", "a/b"}) {
		t.Fatalf("Folders: %v", got)
	}
}

// Every secret name, in any case and any folder, is skipped; public keys
// and look-alikes are kept.
func TestIsSecret(t *testing.T) {
	secret := []string{".env", "a/.ENV", ".envrc", ".env.local", ".env-prod", ".env_dev", "prod.env", "Config/Staging.ENV",
		"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "keys/ID_ED25519_sk", "server.pem", "tls.KEY", "c.p12", "c.pfx",
		"putty.ppk", "app.jks", "release.keystore", "vault.kdbx", ".npmrc", ".netrc", ".git-credentials", ".pgpass",
		"admin/.htpasswd", "credentials.json", "config/Secrets.json", ".aws/credentials", "home/.AWS/Credentials", "credentials",
		".pypirc", "infra/prod.tfvars", "Main.TFVARS", ".docker/config.json", "ci/.Docker/Config.json"}
	for _, p := range secret {
		if !IsSecret(p) {
			t.Errorf("%s is not secret", p)
		}
	}
	kept := []string{"index.html", "id_rsa.pub", "id_ed25519.pub", "environment.html", "env.js", ".gitignore", "keys.html",
		"credentials.html", "my-secrets.md", "id.html", "keyboard.js", "dotenv.txt", "config.json", "src/config.json",
		"docker/config.json", "my.docker/config.json", ".aws/config", "tfvars.md"}
	for _, p := range kept {
		if IsSecret(p) {
			t.Errorf("%s is secret", p)
		}
	}
	// Settings names are read from every .env variant.
	set, err := FromFiles([]File{{Path: "index.html", Content: "x"}, {Path: ".envrc", Content: "export A=1\n"}, {Path: "prod.env", Content: "B=2\n"}, {Path: ".env_dev", Content: "C=3"}})
	if err != nil || !slices.Equal(set.EnvKeys, []string{"A", "B", "C"}) || len(set.Skipped) != 3 {
		t.Fatalf("%+v %v", set, err)
	}
}

func TestFromFilesSkips(t *testing.T) {
	zip := string(ArchiveMagic[0]) + "rest"
	s, err := FromFiles([]File{
		{Path: "index.html", Content: "<h1>hi</h1>"},
		{Path: "logo.png", Content: base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'}), Encoding: EncodingBase64},
		{Path: ".git/config", Content: "x"},
		{Path: ".git/HEAD", Content: "x"},
		{Path: "node_modules/a/b.js", Content: "x"},
		{Path: "sub/.DS_Store", Content: "x"},
		{Path: "__MACOSX/._index.html", Content: "x"},
		{Path: ".env", Content: "API_KEY=abc\n# note\nexport DB_URL=postgres://x\nnot a line\n9BAD=1\nlower_ok = no\n"},
		{Path: "config/.env.production", Content: "STRIPE=sk\n"},
		{Path: "certs/site.PEM", Content: "x"},
		{Path: "id_ed25519", Content: "x"},
		{Path: ".npmrc", Content: "x"},
		{Path: "site.zip", Content: zip},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Files) != 2 || s.Files[0].Path != "index.html" || s.Files[1].Path != "logo.png" || string(s.Files[1].Data) != "\x89PNG" {
		t.Fatalf("files: %+v", s.Files)
	}
	want := []Skipped{
		{Path: ".env", Reason: ReasonSecret}, {Path: ".git/", Reason: ReasonIgnored}, {Path: ".npmrc", Reason: ReasonSecret},
		{Path: "__MACOSX/", Reason: ReasonIgnored}, {Path: "certs/site.PEM", Reason: ReasonSecret},
		{Path: "config/.env.production", Reason: ReasonSecret}, {Path: "id_ed25519", Reason: ReasonSecret},
		{Path: "node_modules/", Reason: ReasonIgnored}, {Path: "site.zip", Reason: ReasonArchive}, {Path: "sub/.DS_Store", Reason: ReasonIgnored},
	}
	if !slices.Equal(s.Skipped, want) {
		t.Fatalf("skipped:\n%+v\nwant\n%+v", s.Skipped, want)
	}
	if !slices.Equal(s.EnvKeys, []string{"API_KEY", "DB_URL", "STRIPE", "lower_ok"}) {
		t.Fatalf("env keys: %v", s.EnvKeys)
	}
	if !s.Has("index.html") || s.Has(".env") {
		t.Fatal("Has")
	}
	if r := s.Result("yard/acme", "abc"); r.Files != 2 || len(r.Skipped) != len(want) {
		t.Fatalf("result: %+v", r)
	}
}

// A .env file saved with a byte order mark keeps its first name, and
// spaces around = are taken, as dotenv tools take them.
func TestEnvKeysBOMAndSpaces(t *testing.T) {
	env := "\xef\xbb\xbfFIRST=1\r\nSECOND = two\nexport THIRD\t=3\nhttp_proxy= x\n  INDENTED =4\nNOT A NAME=5\n"
	s, err := FromFiles([]File{{Path: "a.html"}, {Path: ".env", Content: env}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"FIRST", "INDENTED", "SECOND", "THIRD", "http_proxy"}; !slices.Equal(s.EnvKeys, want) {
		t.Fatalf("env keys %v, want %v", s.EnvKeys, want)
	}
}

func TestEnvKeysCapped(t *testing.T) {
	var b strings.Builder
	for i := range MaxEnvKeys + 50 {
		fmt.Fprintf(&b, "K%d=v\n", i)
	}
	fmt.Fprintf(&b, "%s=v\n", strings.Repeat("A", MaxEnvKeyLen+1))
	s, err := FromFiles([]File{{Path: "a.html"}, {Path: ".env", Content: b.String()}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.EnvKeys) != MaxEnvKeys {
		t.Fatalf("%d keys", len(s.EnvKeys))
	}
	for _, k := range s.EnvKeys {
		if len(k) > MaxEnvKeyLen {
			t.Fatalf("a key over %d: %d", MaxEnvKeyLen, len(k))
		}
	}
}

func TestIsArchive(t *testing.T) {
	tar := make([]byte, TarMagicOffset+len(TarMagic)+10)
	copy(tar[TarMagicOffset:], TarMagic)
	yes := [][]byte{tar, []byte(Bzip2Magic + "9rest")}
	for _, m := range ArchiveMagic {
		yes = append(yes, append(slices.Clone(m), "rest"...))
	}
	for _, d := range yes {
		if !IsArchive(d) {
			t.Errorf("%q is not seen as an archive", d[:min(8, len(d))])
		}
	}
	for _, d := range [][]byte{nil, []byte("<html>"), []byte("PK"), []byte(Bzip2Magic + "x"), []byte(Bzip2Magic)} {
		if IsArchive(d) {
			t.Errorf("%q is seen as an archive", d)
		}
	}
}

func TestFromFilesCaps(t *testing.T) {
	many := make([]File, MaxFiles+1)
	for i := range many {
		many[i] = File{Path: fmt.Sprintf("f%d.txt", i)}
	}
	if _, err := FromFiles(many); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("f%d.txt: an upload may hold at most %d files", MaxFiles, MaxFiles)) {
		t.Fatalf("count: %v", err)
	}
	if _, err := FromFiles(many[:MaxFiles]); err != nil {
		t.Fatalf("at the cap: %v", err)
	}
	big := strings.Repeat("x", MaxFileBytes+1)
	if _, err := FromFiles([]File{{Path: "big.txt", Content: big}}); err == nil || !strings.HasPrefix(err.Error(), "big.txt is over") {
		t.Fatalf("file: %v", err)
	}
	big64 := base64.StdEncoding.EncodeToString([]byte(big))
	if _, err := FromFiles([]File{{Path: "big.bin", Content: big64, Encoding: EncodingBase64}}); err == nil || !strings.HasPrefix(err.Error(), "big.bin is over") {
		t.Fatalf("base64 file: %v", err)
	}
	var total []File
	chunk := strings.Repeat("y", MaxFileBytes)
	for i := range MaxTotalBytes/MaxFileBytes + 1 {
		total = append(total, File{Path: fmt.Sprintf("p%d.txt", i), Content: chunk})
	}
	if _, err := FromFiles(total); err == nil || !strings.Contains(err.Error(), "in all") {
		t.Fatalf("total: %v", err)
	}
	if _, err := FromFiles([]File{{Path: "a", Encoding: "latin-1"}}); err == nil {
		t.Fatal("an unknown encoding was taken")
	}
	if _, err := FromFiles(nil); err == nil {
		t.Fatal("nothing was taken")
	}
	if _, err := FromFiles([]File{{Path: ".env", Content: "A=1"}}); err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Fatalf("all skipped: %v", err)
	}
}

// body is a multipart upload being built, with where each part ends.
type body struct {
	buf bytes.Buffer
	w   *multipart.Writer
}

func newBody() *body {
	b := &body{}
	b.w = multipart.NewWriter(&b.buf)
	return b
}

func (b *body) field(name, value string) *body {
	fw, _ := b.w.CreateFormField(name)
	io.WriteString(fw, value)
	return b
}

func (b *body) file(path string, data []byte) *body {
	b.field(PartPath, path)
	fw, _ := b.w.CreateFormFile(PartFile, "blob")
	fw.Write(data)
	return b
}

func (b *body) done() ([]byte, string) {
	b.w.Close()
	return b.buf.Bytes(), b.w.FormDataContentType()
}

func takeAll(string) bool { return true }

func TestReadMultipart(t *testing.T) {
	data, ct := newBody().field(PartRequestedBy, "Ana").field(PartInputPrefix+"title", "Shop").
		file("mysite/index.html", []byte("<h1>x</h1>")).
		file("mysite/css/a.css", []byte("a{}")).
		file("mysite/.git/HEAD", []byte("ref")).
		file("mysite/.env", []byte("TOKEN=x")).
		file("mysite/backup.tar.gz", []byte{0x1f, 0x8b, 8, 0}).done()
	f, err := ReadMultipart(bytes.NewReader(data), ct, takeAll)
	if err != nil {
		t.Fatal(err)
	}
	if f.Fields[PartRequestedBy] != "Ana" || f.Fields[PartInputPrefix+"title"] != "Shop" {
		t.Fatalf("fields: %v", f.Fields)
	}
	var paths []string
	for _, e := range f.Files {
		paths = append(paths, e.Path)
	}
	if !slices.Equal(paths, []string{"css/a.css", "index.html"}) {
		t.Fatalf("paths (top folder stripped): %v", paths)
	}
	want := []Skipped{{Path: ".env", Reason: ReasonSecret}, {Path: ".git/", Reason: ReasonIgnored}, {Path: "backup.tar.gz", Reason: ReasonArchive}}
	if !slices.Equal(f.Skipped, want) || !slices.Equal(f.EnvKeys, []string{"TOKEN"}) {
		t.Fatalf("skipped %+v, env %v", f.Skipped, f.EnvKeys)
	}

	// No common folder: nothing is stripped.
	data, ct = newBody().file("a/index.html", nil).file("b/x.css", nil).done()
	f, err = ReadMultipart(bytes.NewReader(data), ct, nil)
	if err != nil || f.Files[0].Path != "a/index.html" {
		t.Fatalf("%v %+v", err, f)
	}
	// One file at the top: nothing is stripped.
	data, ct = newBody().file("site/index.html", nil).file("x.css", nil).done()
	if f, err = ReadMultipart(bytes.NewReader(data), ct, nil); err != nil || f.Files[0].Path != "site/index.html" {
		t.Fatalf("%v %+v", err, f)
	}
}

func TestReadMultipartRefusesBadParts(t *testing.T) {
	cases := map[string]*body{
		"without a path part":    newBody().field(PartFile, "x"),
		"has no file part after": newBody().field(PartPath, "a.html"),
		"must be followed":       newBody().field(PartPath, "a.html").field(PartPath, "b.html"),
		"after the first file":   newBody().file("a.html", nil).field(PartRequestedBy, "x"),
		"does not take":          newBody().field("other", "x").file("a.html", nil),
		"twice":                  newBody().field(PartRequestedBy, "a").field(PartRequestedBy, "b").file("a.html", nil),
		"longer than":            newBody().field(PartPath, strings.Repeat("a", MaxPathPart+1)),
		"control character":      newBody().file("a\x01.html", nil),
		". or ..":                newBody().file("../a.html", nil),
		"differ only by":         newBody().file("A.html", nil).file("a.html", nil),
		"has no files":           newBody(),
	}
	for want, b := range cases {
		data, ct := b.done()
		field := func(n string) bool { return n == PartRequestedBy }
		if _, err := ReadMultipart(bytes.NewReader(data), ct, field); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	for _, ct := range []string{"", "application/json", "multipart/form-data", "multipart/mixed; boundary=x"} {
		if _, err := ReadMultipart(strings.NewReader(""), ct, nil); err == nil {
			t.Errorf("content type %q taken", ct)
		}
	}
	if _, err := ReadMultipart(strings.NewReader("--x\r\nbroken"), "multipart/form-data; boundary=x", nil); err == nil {
		t.Error("a broken body was taken")
	}
}

// countingReader counts what is read from it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// refusedEarly reads data with ReadMultipart and checks the refusal names
// want and that no more than slack bytes past stop were read.
func refusedEarly(t *testing.T, b *body, stop int, want string) {
	t.Helper()
	// What follows must never be read.
	b.file("after.bin", bytes.Repeat([]byte{'z'}, 8<<20))
	data, ct := b.done()
	cr := &countingReader{r: bytes.NewReader(data)}
	_, err := ReadMultipart(cr, ct, nil)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%v, want %q", err, want)
	}
	const slack = 64 << 10
	if cr.n > stop+slack {
		t.Fatalf("read %d bytes, the refusal was at %d", cr.n, stop)
	}
}

func TestReadMultipartCapsMidStream(t *testing.T) {
	t.Run("files", func(t *testing.T) {
		b := newBody()
		for i := range MaxFiles {
			b.file(fmt.Sprintf("f%d.txt", i), nil)
		}
		b.field(PartPath, "one-too-many.txt")
		stop := b.buf.Len()
		fw, _ := b.w.CreateFormFile(PartFile, "x")
		fw.Write(bytes.Repeat([]byte{'q'}, 1<<20))
		refusedEarly(t, b, stop, fmt.Sprintf("one-too-many.txt: an upload may hold at most %d files", MaxFiles))
	})
	t.Run("file", func(t *testing.T) {
		b := newBody().file("a.html", nil)
		b.field(PartPath, "assets/video.mp4")
		stop := b.buf.Len() + MaxFileBytes
		fw, _ := b.w.CreateFormFile(PartFile, "x")
		fw.Write(bytes.Repeat([]byte{'v'}, MaxFileBytes+(8<<20)))
		refusedEarly(t, b, stop, "assets/video.mp4 is over")
	})
	t.Run("total", func(t *testing.T) {
		b := newBody()
		chunk := bytes.Repeat([]byte{'t'}, MaxFileBytes)
		n := MaxTotalBytes / MaxFileBytes
		for i := range n {
			b.file(fmt.Sprintf("p%d.bin", i), chunk)
		}
		b.file("last.bin", []byte{'!'})
		stop := b.buf.Len()
		refusedEarly(t, b, stop, "last.bin: with it the files come to more than")
	})
}

func TestReadMultipartBodyCap(t *testing.T) {
	b := newBody()
	b.file("node_modules/huge.bin", bytes.Repeat([]byte{'n'}, MaxBody))
	data, ct := b.done()
	rec := httptest.NewRecorder()
	r := http.MaxBytesReader(rec, io.NopCloser(bytes.NewReader(data)), MaxBody)
	if _, err := ReadMultipart(r, ct, nil); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("over the body cap: %v", err)
	}
}

func FuzzCheckPath(f *testing.F) {
	for _, s := range []string{"index.html", "../x", "a//b", "C:/x", `a\b`, "a/./b", ".git/HEAD", "\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		if CheckPath(p) != nil {
			return
		}
		for _, s := range strings.Split(p, "/") {
			if s == "" || s == "." || s == ".." {
				t.Fatalf("%q passed with part %q", p, s)
			}
		}
		if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") || len(p) > MaxPathBytes {
			t.Fatalf("%q passed", p)
		}
	})
}

func FuzzFromFiles(f *testing.F) {
	f.Add("index.html", "<h1>x</h1>", "")
	f.Add("a.png", "iVBORw0KGgo=", EncodingBase64)
	f.Add(".env", "A=1", "")
	f.Fuzz(func(t *testing.T, p, content, enc string) {
		s, err := FromFiles([]File{{Path: p, Content: content, Encoding: enc}, {Path: "z/index.html", Content: "x"}})
		if err != nil {
			if len(content) > 8 && !strings.Contains(Show(p), content) && !strings.Contains(p, content) && !strings.Contains(enc, content) && strings.Contains(err.Error(), content) {
				t.Fatalf("the error quotes the content: %v", err)
			}
			return
		}
		for _, e := range s.Files {
			if CheckPath(e.Path) != nil || IsSecret(e.Path) || IsArchive(e.Data) {
				t.Fatalf("kept %q", e.Path)
			}
			if _, ign := ignoredPart(e.Path); ign {
				t.Fatalf("kept ignored %q", e.Path)
			}
		}
	})
}

func FuzzReadMultipart(f *testing.F) {
	data, ct := newBody().field(PartRequestedBy, "a").file("s/index.html", []byte("x")).file("s/.env", []byte("K=v")).done()
	f.Add(data, ct)
	f.Add([]byte("--x\r\nContent-Disposition: form-data; name=\"path\"\r\n\r\na\r\n--x--"), "multipart/form-data; boundary=x")
	f.Fuzz(func(t *testing.T, data []byte, ct string) {
		form, err := ReadMultipart(bytes.NewReader(data), ct, takeAll)
		if err != nil {
			return
		}
		total := 0
		for _, e := range form.Files {
			if CheckPath(e.Path) != nil || IsSecret(e.Path) || IsArchive(e.Data) || len(e.Data) > MaxFileBytes {
				t.Fatalf("kept %q", e.Path)
			}
			total += len(e.Data)
		}
		if total > MaxTotalBytes || len(form.Files) > MaxFiles {
			t.Fatal("over the caps")
		}
	})
}
