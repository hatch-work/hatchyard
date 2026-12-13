package upload

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// memKeeper is a Keeper in memory; fail, when set, fails every Write.
type memKeeper struct {
	files map[string][]byte
	fail  error
}

func newMemKeeper() *memKeeper { return &memKeeper{files: map[string][]byte{}} }

func (m *memKeeper) Write(p string, at int, data []byte) error {
	if m.fail != nil {
		return m.fail
	}
	cur, ok := m.files[p]
	if at == 0 && ok || at != 0 && len(cur) != at {
		return fmt.Errorf("%s holds %d bytes, not %d", p, len(cur), at)
	}
	m.files[p] = append(append([]byte{}, cur...), data...)
	return nil
}

func (m *memKeeper) Truncate(p string, size int) error {
	if size == 0 {
		delete(m.files, p)
		return nil
	}
	m.files[p] = m.files[p][:size]
	return nil
}

func (m *memKeeper) Read(p string) ([]byte, error) {
	d, ok := m.files[p]
	if !ok {
		return nil, errors.New("no such file")
	}
	return d, nil
}

// A Stream checks each part as FromFiles does, counts across parts, keeps
// nothing of a refused part, and hands back the kept bytes at the end.
func TestStream(t *testing.T) {
	k := newMemKeeper()
	s := NewStream()
	if err := s.Add([]File{{Path: "index.html", Content: "hi"}, {Path: ".env", Content: "A=1"}, {Path: "node_modules/x.js", Content: "x"}}, k); err != nil {
		t.Fatal(err)
	}
	if s.Files() != 1 || s.Bytes() != 2 || len(s.Skipped()) != 2 || s.b.files[0].Data != nil || len(k.files) != 1 {
		t.Fatalf("after part 1: %d %d %v %v", s.Files(), s.Bytes(), s.Skipped(), k.files)
	}
	// A path again, in any case, and the part is refused whole: a.html,
	// written before the refusal, is taken back.
	if err := s.Add([]File{{Path: "a.html", Content: "a"}, {Path: "INDEX.html", Content: "x"}}, k); err == nil || !strings.Contains(err.Error(), "case") {
		t.Fatalf("a path again: %v", err)
	}
	if s.Files() != 1 || s.Bytes() != 2 || k.files["a.html"] != nil {
		t.Fatalf("a refused part changed the stream: %d %d %v", s.Files(), s.Bytes(), k.files)
	}
	// A keeper that fails refuses the part too.
	k.fail = errors.New("disk full")
	if err := s.Add([]File{{Path: "b.html", Content: "b"}}, k); err == nil || !strings.Contains(err.Error(), "b.html could not be kept") {
		t.Fatalf("keep failed: %v", err)
	}
	k.fail = nil
	if err := s.Add([]File{{Path: "a.html", Content: "a"}, {Path: "b.html", Content: "b"}}, k); err != nil {
		t.Fatal(err)
	}
	// The total counts across parts.
	big := strings.Repeat("x", MaxFileBytes)
	for i := range MaxTotalBytes / MaxFileBytes {
		if err := s.Add([]File{{Path: "big" + string(rune('a'+i)), Content: big}}, k); err != nil && i < MaxTotalBytes/MaxFileBytes-1 {
			t.Fatalf("big %d: %v", i, err)
		} else if err != nil && !strings.Contains(err.Error(), "in all") {
			t.Fatalf("over the total: %v", err)
		}
	}
	set, err := s.Finish(k)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range set.Files {
		paths = append(paths, f.Path)
	}
	if !slices.Contains(paths, "a.html") || string(set.Files[0].Data) != "a" || set.Skipped[0].Path != ".env" {
		t.Fatalf("set: %v %v", paths, set.Skipped)
	}
	// A file that changed while kept is refused.
	k.files["a.html"] = []byte("??")
	if _, err := s.Finish(k); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed: %v", err)
	}
}

// A file sent in pieces is put together in order; a piece out of order is
// refused and changes nothing; several files may be open at once; the
// caps count the whole file; Finish waits for every last piece.
func TestStreamPieces(t *testing.T) {
	k := newMemKeeper()
	s := NewStream()
	piece := func(p string, off int, data string, more bool) File {
		return File{Path: p, Content: data, Offset: int64(off), More: more}
	}
	if err := s.Add([]File{piece("big.js", 0, "aaa", true), piece("img.svg", 0, "<s", true)}, k); err != nil {
		t.Fatal(err)
	}
	if s.Files() != 0 || s.Bytes() != 5 || len(s.Open()) != 2 {
		t.Fatalf("two open: %d %d %v", s.Files(), s.Bytes(), s.Open())
	}
	// Wrong offsets: the part is refused, and what it wrote is taken back.
	for _, f := range []File{piece("big.js", 2, "b", true), piece("big.js", 4, "b", true), piece("new.js", 3, "b", false)} {
		if err := s.Add([]File{piece("img.svg", 2, "/>", false), f}, k); err == nil || !strings.Contains(err.Error(), "offset") {
			t.Fatalf("%+v: %v", f, err)
		}
	}
	if string(k.files["img.svg"]) != "<s" || s.Bytes() != 5 || len(s.Open()) != 2 {
		t.Fatalf("a refused part changed the stream: %q %d %v", k.files["img.svg"], s.Bytes(), s.Open())
	}
	if _, err := s.Finish(k); err == nil || !strings.Contains(err.Error(), "big.js, img.svg") {
		t.Fatalf("finish with open files: %v", err)
	}
	// A whole file of an open path is a piece at the wrong offset.
	if err := s.Add([]File{{Path: "big.js", Content: "x"}}, k); err == nil || !strings.Contains(err.Error(), "offset 3") {
		t.Fatalf("whole over open: %v", err)
	}
	if err := s.Add([]File{piece("big.js", 3, "bbb", true), piece("img.svg", 2, "/>", false)}, k); err != nil {
		t.Fatal(err)
	}
	if err := s.Add([]File{piece("big.js", 6, "c", false)}, k); err != nil {
		t.Fatal(err)
	}
	// The finished path cannot be sent again.
	if err := s.Add([]File{piece("big.js", 0, "x", true)}, k); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("again: %v", err)
	}
	set, err := s.Finish(k)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 2 || string(set.Files[0].Data) != "aaabbbc" || string(set.Files[1].Data) != "<s/>" || set.Bytes != 11 {
		t.Fatalf("set: %+v", set.Files)
	}
}

// The checks of content run on the whole file at its last piece: a .env
// file sent in pieces gives its setting names and is not kept; an archive
// whose marker only the whole file shows is skipped too.
func TestStreamPiecesCheckedWhole(t *testing.T) {
	k := newMemKeeper()
	s := NewStream()
	tar := make([]byte, TarMagicOffset+len(TarMagic)+10)
	copy(tar[TarMagicOffset:], TarMagic)
	if err := s.Add([]File{{Path: ".env", Content: "API_", More: true}, {Path: "b.bin", Content: string(tar[:100]), More: true}}, k); err != nil {
		t.Fatal(err)
	}
	if err := s.Add([]File{{Path: ".env", Content: "KEY=s3cret\nOTHER=1", Offset: 4}, {Path: "b.bin", Content: string(tar[100:]), Offset: 100}, {Path: "i.html", Content: "x"}}, k); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.files[".env"]; ok || k.files["b.bin"] != nil || s.Bytes() != 1 {
		t.Fatalf("skipped files kept: %v %d", k.files, s.Bytes())
	}
	set, err := s.Finish(k)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(set.EnvKeys, []string{"API_KEY", "OTHER"}) || len(set.Skipped) != 2 || set.Skipped[0].Reason != ReasonSecret || set.Skipped[1].Reason != ReasonArchive {
		t.Fatalf("set: %v %v", set.EnvKeys, set.Skipped)
	}
}

// The caps count a file's pieces together: a file over MaxFileBytes, or
// pieces that bring the upload over MaxTotalBytes, are refused.
func TestStreamPiecesCaps(t *testing.T) {
	k := newMemKeeper()
	s := NewStream()
	half := strings.Repeat("x", MaxFileBytes/2+1)
	if err := s.Add([]File{{Path: "a", Content: half, More: true}}, k); err != nil {
		t.Fatal(err)
	}
	if err := s.Add([]File{{Path: "a", Content: half, Offset: int64(len(half))}}, k); err == nil || !strings.Contains(err.Error(), "MB") {
		t.Fatalf("over a file's cap: %v", err)
	}
	full := strings.Repeat("y", MaxFileBytes)
	n := 0
	var err error
	for i := 0; err == nil && i < 10; i++ {
		err = s.Add([]File{{Path: fmt.Sprintf("f%d", i), Content: full, More: true}}, k)
		n++
	}
	if err == nil || !strings.Contains(err.Error(), "in all") || s.Bytes() > MaxTotalBytes {
		t.Fatalf("over the total after %d: %v (%d bytes)", n, err, s.Bytes())
	}
}

// FromFiles takes whole files only.
func TestFromFilesRefusesPieces(t *testing.T) {
	for _, f := range []File{{Path: "a", Content: "x", More: true}, {Path: "a", Content: "x", Offset: 3}} {
		if _, err := FromFiles([]File{f}); err == nil || !strings.Contains(err.Error(), "sites.upload_part") {
			t.Errorf("%+v: %v", f, err)
		}
	}
}
