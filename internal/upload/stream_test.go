package upload

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A Stream checks each part as FromFiles does, counts across parts, keeps
// nothing of a refused part, and hands back the kept bytes at the end.
func TestStream(t *testing.T) {
	kept := map[string][]byte{}
	keep := func(p string, d []byte) error { kept[p] = d; return nil }
	s := NewStream()
	if err := s.Add([]File{{Path: "index.html", Content: "hi"}, {Path: ".env", Content: "A=1"}, {Path: "node_modules/x.js", Content: "x"}}, keep); err != nil {
		t.Fatal(err)
	}
	if s.Files() != 1 || s.Bytes() != 2 || len(s.Skipped()) != 2 || s.b.files[0].Data != nil {
		t.Fatalf("after part 1: %d %d %v", s.Files(), s.Bytes(), s.Skipped())
	}
	// A path again, in any case, and the part is refused whole.
	if err := s.Add([]File{{Path: "a.html", Content: "a"}, {Path: "INDEX.html", Content: "x"}}, keep); err == nil || !strings.Contains(err.Error(), "case") {
		t.Fatalf("a path again: %v", err)
	}
	if s.Files() != 1 || s.Bytes() != 2 {
		t.Fatalf("a refused part changed the stream: %d %d", s.Files(), s.Bytes())
	}
	// A keep that fails refuses the part too.
	if err := s.Add([]File{{Path: "b.html", Content: "b"}}, func(string, []byte) error { return errors.New("disk full") }); err == nil || !strings.Contains(err.Error(), "b.html could not be kept") {
		t.Fatalf("keep failed: %v", err)
	}
	if err := s.Add([]File{{Path: "a.html", Content: "a"}, {Path: "b.html", Content: "b"}}, keep); err != nil {
		t.Fatal(err)
	}
	// The total counts across parts.
	big := strings.Repeat("x", MaxFileBytes)
	for i := range MaxTotalBytes / MaxFileBytes {
		if err := s.Add([]File{{Path: "big" + string(rune('a'+i)), Content: big}}, func(string, []byte) error { return nil }); err != nil && i < MaxTotalBytes/MaxFileBytes-1 {
			t.Fatalf("big %d: %v", i, err)
		} else if err != nil && !strings.Contains(err.Error(), "in all") {
			t.Fatalf("over the total: %v", err)
		}
	}
	set, err := s.Finish(func(p string) ([]byte, error) {
		if d, ok := kept[p]; ok {
			return d, nil
		}
		return []byte(big), nil
	})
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
	if _, err := s.Finish(func(string) ([]byte, error) { return []byte("??"), nil }); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed: %v", err)
	}
}
