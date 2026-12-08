package console

import "github.com/hatch-work/hatchyard/internal/catalog"

// entryKey names an entry in the index: its kind and name.
func entryKey(kind catalog.Kind, name string) string {
	return string(kind) + "/" + name
}

// entries returns every shipped catalog entry, in catalog order. The
// slice is shared: callers must not change it.
func (s *Server) entries() []catalog.Entry { return s.shipped }

// entry finds one entry by kind and name.
func (s *Server) entry(kind catalog.Kind, name string) (*catalog.Entry, bool) {
	i, ok := s.entryIndex[entryKey(kind, name)]
	if !ok {
		return nil, false
	}
	return &s.shipped[i], true
}
