package console

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Ask's files: checked when they come back from the sandbox, then served
// only to signed-in members of the team. Spreadsheets and slides are
// downloads; a web page is shown at /ask/sites/<id> under siteCSP.

// siteCSP is the policy an analytics page runs under. The sandbox
// directive without allow-same-origin gives the page an opaque origin: it
// cannot read the console's cookies or storage, and its requests carry no
// session. It may run its own inline script and style and show data:
// images; it loads nothing, connects nowhere, submits no form and cannot be
// framed.
const siteCSP = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"

// downloadCSP is the policy on every downloaded file, should a browser
// ever show one instead of saving it.
const downloadCSP = "sandbox; default-src 'none'; frame-ancestors 'none'"

const (
	askHTMLMax     = 5 << 20
	askZipEntries  = 5000
	askZipUnpacked = 200 << 20
)

var askMime = map[string]string{
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"html": "text/html; charset=utf-8",
}

// askKindWords names a kind of file for people.
var askKindWords = map[string]string{"xlsx": "Excel sheet", "pptx": "Slides", "html": "Analytics page"}

// checkAskFile checks a file is what its name says and safe to hand out.
// The error says why not, in words.
func checkAskFile(kind string, body []byte) error {
	switch kind {
	case "html":
		if len(body) > askHTMLMax {
			return errors.New("the web page is over 5 MB.")
		}
		if !utf8.Valid(body) {
			return errors.New("the web page is not UTF-8 text.")
		}
		head := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(string(body[:min(len(body), 2048)]), string(rune(0xFEFF)))))
		if !strings.HasPrefix(head, "<!doctype html") && !strings.HasPrefix(head, "<html") {
			return errors.New("the web page does not start as an HTML document.")
		}
		return nil
	case "xlsx", "pptx":
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			return errors.New("the file is not a valid Office document.")
		}
		if len(zr.File) > askZipEntries {
			return errors.New("the file has too many parts.")
		}
		want := map[string]string{"xlsx": "xl/workbook.xml", "pptx": "ppt/presentation.xml"}[kind]
		var total uint64
		has := map[string]bool{}
		for _, f := range zr.File {
			name := strings.ToLower(f.Name)
			has[name] = true
			total += f.UncompressedSize64
			if total > askZipUnpacked {
				return errors.New("the file unpacks to more than 200 MB.")
			}
			if strings.Contains(name, "vbaproject") || strings.HasSuffix(name, ".bin") && strings.Contains(name, "activex") {
				return errors.New("the file carries macros, which Ask never hands out.")
			}
			if strings.HasPrefix(name, "xl/externallinks/") {
				return errors.New("the file links to other files, which Ask never hands out.")
			}
			if name == "[content_types].xml" {
				ct, err := readZipEntry(f, 1<<20)
				if err != nil {
					return errors.New("the file is not a valid Office document.")
				}
				if bytes.Contains(bytes.ToLower(ct), []byte("macroenabled")) {
					return errors.New("the file carries macros, which Ask never hands out.")
				}
			}
		}
		if !has["[content_types].xml"] || !has[want] {
			return fmt.Errorf("the file is not a valid %s.", askKindWords[kind])
		}
		return nil
	}
	return errors.New("Ask keeps Excel sheets, slide decks and web pages only.")
}

func readZipEntry(f *zip.File, max int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("too big")
	}
	return b, nil
}

// artifactFor loads an artifact of the signed-in member's team, records
// how it was reached, and answers 404 or 410 itself when it cannot be
// shown.
func (s *Server) artifactFor(w http.ResponseWriter, r *http.Request) (askArtifact, []byte, bool) {
	st := stateOf(r)
	a, err := s.store.AskArtifactOfTeam(st.member.TeamID, r.PathValue("art"))
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "File not found", "There is no Ask file at this address in your team. It may be in another team, or the link is wrong.")
		return a, nil, false
	}
	if err != nil {
		panic(err)
	}
	if a.Deleted {
		s.message(w, http.StatusGone, "This file was deleted", "Ask deletes files 7 days after it makes them unless someone keeps them. Ask again to make it fresh.")
		return a, nil, false
	}
	body, err := s.store.AskArtifactBody(st.member.TeamID, a.ID)
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusGone, "This file was deleted", "Ask deletes files 7 days after it makes them unless someone keeps them. Ask again to make it fresh.")
		return a, nil, false
	}
	if err != nil {
		panic(err)
	}
	return a, body, true
}

// askSeen records that someone reached an artifact: its asker opening it,
// or anyone else (it was shared).
func (s *Server) askSeen(r *http.Request, a askArtifact, kind string) {
	st := stateOf(r)
	if a.AccountID != st.account.ID {
		kind = "shared_" + kind
	}
	if err := s.store.AskEvent(a.TeamID, a.ConvID, a.ID, st.account.ID, kind, s.now()); err != nil {
		fmt.Fprintf(s.log, "hatchyard console: an Ask event could not be saved: %v\n", err)
	}
}

// askDownload hands out any artifact as a download.
func (s *Server) askDownload(w http.ResponseWriter, r *http.Request) {
	a, body, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	s.askSeen(r, a, "download")
	h := w.Header()
	h.Set("Content-Security-Policy", downloadCSP)
	h.Set("Content-Type", askMime[a.Kind])
	if a.Kind == "html" {
		// Saved, never shown here: the page is shown under /ask/sites/.
		h.Set("Content-Type", "application/octet-stream")
	}
	h.Set("Content-Disposition", `attachment; filename="`+safeFileName(a.Name)+`"`)
	h.Set("Referrer-Policy", "no-referrer")
	w.Write(body)
}

// askSite shows an analytics page under siteCSP.
func (s *Server) askSite(w http.ResponseWriter, r *http.Request) {
	a, body, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	if a.Kind != "html" {
		s.message(w, http.StatusNotFound, "Not a web page", "This Ask file is a download, not a web page. Open it from its conversation.")
		return
	}
	s.askSeen(r, a, "open")
	h := w.Header()
	h.Set("Content-Security-Policy", siteCSP)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Write(body)
}
