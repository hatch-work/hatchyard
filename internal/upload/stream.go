package upload

// An upload sent in parts (the gateway's upload sessions): each part's
// files are checked at once, as FromFiles checks them, and the caps count
// across every part. The kept files' bytes go to a Keeper as they come,
// so the stream holds only their paths and sizes.
//
// A file too big for one part is sent in pieces: each piece has the
// file's path, its offset (the bytes of the file sent before it) and
// more (true on every piece but the last). The file is open from its
// first piece to its last; several may be open at once. The caps count
// the file's bytes as its pieces come; the checks of its content (secret
// and archive, a .env file's setting names) run once the last piece is
// in, on the whole file.

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Keeper holds the bytes of a Stream's files, by path.
type Keeper interface {
	// Write puts data at offset at of the file at path, which holds
	// exactly at bytes (none, when at is 0, and then it is made).
	Write(path string, at int, data []byte) error
	// Truncate cuts the file at path to size bytes; at 0 it is removed.
	Truncate(path string, size int) error
	// Read is the file at path.
	Read(path string) ([]byte, error)
}

// Stream checks an upload that comes in parts.
type Stream struct {
	b *builder
	// open are the files whose last piece has not come, by path: how
	// many bytes came so far, and whether the file is dropped (ignored).
	open map[string]openFile
}

// openFile is a file sent in pieces whose last piece has not come.
type openFile struct {
	size    int
	ignored bool
}

// OpenFile is a file of the upload whose last piece has not come yet.
type OpenFile = model.UploadOpenFile

// NewStream begins an upload sent in parts.
func NewStream() *Stream { return &Stream{b: newBuilder(), open: map[string]openFile{}} }

// Add checks the files of one part, as FromFiles does, with the caps and
// the duplicate check counted across every part so far, and hands the
// kept bytes to k. A part refused, or whose keeping fails, changes
// nothing: the stream and k are as they were before it.
func (s *Stream) Add(files []File, k Keeper) error {
	if len(files) == 0 {
		return errors.New("files is empty: give at least one file")
	}
	saved, savedOpen := s.b.clone(), maps.Clone(s.open)
	p := &part{k: k, before: map[string]int{}}
	err := s.add(files, p)
	if err != nil {
		s.b, s.open = saved, savedOpen
		// Each file this part wrote goes back to its size before it.
		for path, size := range p.before {
			_ = k.Truncate(path, size)
		}
		return err
	}
	// A finished file found secret or an archive is dropped only now, so
	// a refused part could put it back.
	for _, path := range p.drop {
		_ = k.Truncate(path, 0)
	}
	return nil
}

// part is what one Add did to its Keeper.
type part struct {
	k Keeper
	// before is each file's size before the part first wrote it.
	before map[string]int
	// drop are the finished files that are not kept after all.
	drop []string
}

// write writes data at at of path, noting the file's size before.
func (p *part) write(path string, at int, data []byte) error {
	if _, ok := p.before[path]; !ok {
		p.before[path] = at
	}
	if err := p.k.Write(path, at, data); err != nil {
		return fmt.Errorf("%s could not be kept on the server: %w", Show(path), err)
	}
	return nil
}

func (s *Stream) add(files []File, p *part) error {
	for _, f := range files {
		if f.Offset < 0 {
			return fmt.Errorf("%s: offset must be 0 or more", Show(f.Path))
		}
		if _, open := s.open[f.Path]; open || f.Offset != 0 || f.More {
			if err := s.piece(f, p); err != nil {
				return err
			}
			continue
		}
		ignored, err := s.b.begin(f.Path)
		if err != nil {
			return err
		}
		if ignored {
			continue
		}
		data, err := decode(f)
		if err != nil {
			return err
		}
		if err := s.keep(f.Path, data, p); err != nil {
			return err
		}
	}
	return nil
}

// keep adds a whole file's content to the builder, and to the keeper
// when it is kept.
func (s *Stream) keep(path string, data []byte, p *part) error {
	before := len(s.b.files)
	if err := s.b.add(path, data); err != nil {
		return err
	}
	if len(s.b.files) > before {
		if err := p.write(path, 0, data); err != nil {
			return err
		}
		// Only the path and size stay here; the keeper holds the bytes.
		s.b.files[before].Data = nil
		s.b.sizes[path] = len(data)
	}
	return nil
}

// piece takes one piece of a file sent in pieces.
func (s *Stream) piece(f File, p *part) error {
	o, open := s.open[f.Path]
	switch {
	case !open && f.Offset != 0:
		return fmt.Errorf("%s: no piece of this file came before, so its first piece must have offset 0", Show(f.Path))
	case open && int64(o.size) != f.Offset:
		return fmt.Errorf("%s: the next piece must have offset %d, the bytes of the file received so far, not %d", Show(f.Path), o.size, f.Offset)
	case !open:
		ignored, err := s.b.begin(f.Path)
		if err != nil {
			return err
		}
		o.ignored = ignored
	}
	data, err := decode(f)
	if err != nil {
		return err
	}
	if o.size+len(data) > MaxFileBytes {
		return tooBig(f.Path)
	}
	if !o.ignored {
		if s.b.total+len(data) > MaxTotalBytes {
			return fmt.Errorf("%s: with this piece the files come to more than %s; an upload may hold at most %s in all", Show(f.Path), mb(MaxTotalBytes), mb(MaxTotalBytes))
		}
		if err := p.write(f.Path, o.size, data); err != nil {
			return err
		}
		s.b.total += len(data)
	}
	o.size += len(data)
	if f.More {
		s.open[f.Path] = o
		return nil
	}
	delete(s.open, f.Path)
	if o.ignored {
		return nil
	}
	// The last piece: the whole file is checked as a whole file is.
	whole, err := p.k.Read(f.Path)
	if err != nil {
		return fmt.Errorf("%s could not be read back on the server: %w", Show(f.Path), err)
	}
	if len(whole) != o.size {
		return fmt.Errorf("%s changed on the server while it was kept; begin the upload again", Show(f.Path))
	}
	s.b.total -= o.size
	before := len(s.b.files)
	if err := s.b.add(f.Path, whole); err != nil {
		return err
	}
	if len(s.b.files) > before {
		s.b.files[before].Data = nil
		s.b.sizes[f.Path] = o.size
	} else {
		p.drop = append(p.drop, f.Path)
	}
	return nil
}

// Files is how many files the stream keeps so far, open ones not
// counted; Bytes what they hold, open ones counted.
func (s *Stream) Files() int { return len(s.b.files) }

// Bytes is what the kept and open files hold together.
func (s *Stream) Bytes() int { return s.b.total }

// Open are the files whose last piece has not come, in path order; never
// nil.
func (s *Stream) Open() []OpenFile {
	out := []OpenFile{}
	for _, path := range slices.Sorted(maps.Keys(s.open)) {
		out = append(out, OpenFile{Path: path, BytesReceived: s.open[path].size})
	}
	return out
}

// Skipped is what was left out so far, in path order; never nil.
func (s *Stream) Skipped() []Skipped {
	out := append([]Skipped{}, s.b.skipped...)
	sortSkipped(out)
	return out
}

// Finish is the stream's checked set, each kept file's bytes read back
// from k. It is refused while a file is open.
func (s *Stream) Finish(k Keeper) (*Set, error) {
	if open := s.Open(); len(open) > 0 {
		names := make([]string, 0, min(len(open), 5))
		for _, o := range open[:min(len(open), 5)] {
			names = append(names, Show(o.Path))
		}
		more := ""
		if len(open) > len(names) {
			more = fmt.Sprintf(" and %d more", len(open)-len(names))
		}
		return nil, fmt.Errorf("the upload has files whose last piece has not come: %s%s. Send the rest of each, its last piece without more, first", strings.Join(names, ", "), more)
	}
	b := s.b.clone()
	set, err := b.finish(false)
	if err != nil {
		return nil, err
	}
	for i := range set.Files {
		p := set.Files[i].Path
		data, err := k.Read(p)
		if err != nil {
			return nil, fmt.Errorf("%s could not be read back on the server: %w", Show(p), err)
		}
		if len(data) != s.b.sizes[p] {
			return nil, fmt.Errorf("%s changed on the server while it was kept; begin the upload again", Show(p))
		}
		set.Files[i].Data = data
	}
	return set, nil
}

// sortSkipped sorts skipped by path.
func sortSkipped(skipped []Skipped) {
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Path < skipped[j].Path })
}

// clone is a copy of b that later adds to either do not change the other.
func (b *builder) clone() *builder {
	c := *b
	c.files = append([]Entry(nil), b.files...)
	c.skipped = append([]Skipped(nil), b.skipped...)
	c.envKeys = maps.Clone(b.envKeys)
	c.lower = maps.Clone(b.lower)
	c.ignored = maps.Clone(b.ignored)
	c.sizes = maps.Clone(b.sizes)
	return &c
}
