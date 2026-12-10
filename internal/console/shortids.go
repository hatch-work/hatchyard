package console

import "strings"

// Workspace names are free text and may repeat within a team. Where two
// share a name, lists show a short id beside each so people can tell them
// apart: its address (the slug), or for an install with none, the start of
// its id. A name no other workspace shares shows nothing extra.

// shortIDLen is how much of an install's id stands for it when it has no
// address of its own.
const shortIDLen = 6

// sameName is how names are compared for repeats: case and outer spaces
// do not tell two names apart for a reader.
func sameName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// repeatedNames are the names, compared by sameName, that more than one
// of names has.
func repeatedNames(names []string) map[string]bool {
	seen, out := map[string]bool{}, map[string]bool{}
	for _, n := range names {
		k := sameName(n)
		if seen[k] {
			out[k] = true
		}
		seen[k] = true
	}
	return out
}

// shortIDs is the short id of each of ins, by install row id, whose name
// another of ins shares. It reads the store only when a name repeats.
func (s *Server) shortIDs(teamID int64, ins []Install) map[string]string {
	names := make([]string, len(ins))
	for i, in := range ins {
		names[i] = in.Name
	}
	dup := repeatedNames(names)
	if len(dup) == 0 {
		return nil
	}
	slugs, err := s.store.InstallSlugs(teamID)
	if err != nil {
		panic(err)
	}
	out := map[string]string{}
	for _, in := range ins {
		if !dup[sameName(in.Name)] {
			continue
		}
		if sl := slugs[in.ID]; sl != "" {
			out[in.ID] = sl
		} else {
			out[in.ID] = in.ID[:min(len(in.ID), shortIDLen)]
		}
	}
	return out
}

// installRows are ins as list rows, with short ids where names repeat.
func (s *Server) installRows(teamID int64, ins []Install) []installRow {
	short := s.shortIDs(teamID, ins)
	out := make([]installRow, 0, len(ins))
	for _, in := range ins {
		row := rowOf(in)
		row.Short = short[in.ID]
		out = append(out, row)
	}
	return out
}

// orderShortIDs sets Short on each row whose name another row shares: the
// order's address, or the start of its id.
func orderShortIDs(rows []orderRow, slugs []string) {
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Name
	}
	dup := repeatedNames(names)
	for i := range rows {
		if !dup[sameName(rows[i].Name)] {
			continue
		}
		if slugs[i] != "" {
			rows[i].Short = slugs[i]
		} else {
			rows[i].Short = rows[i].ID[:min(len(rows[i].ID), shortIDLen)]
		}
	}
}
