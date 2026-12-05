package console

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Ask's files: checked when they come back from the sandbox, then served
// only to signed-in members of the team. Spreadsheets and slides are
// downloads. A report page has no script at all (checkReportHTML); it is
// shown inside a console page that says it was made by AI, in a sandboxed
// frame (askSite), and its own address (askSiteRaw) answers only inside
// that frame. A separate domain for report pages is later work (spec).

// reportCSP is the policy a report page is served under: an opaque origin
// with no script, nothing loaded but data: images and inline style, no
// form, no navigation; it may be framed only by the console's own page.
const reportCSP = "sandbox; default-src 'none'; img-src data:; style-src 'unsafe-inline'; form-action 'none'; navigate-to 'none'; frame-ancestors 'self'"

// downloadCSP is the policy on every downloaded file, should a browser
// ever show one instead of saving it.
const downloadCSP = "sandbox; default-src 'none'; frame-ancestors 'none'"

const (
	askHTMLMax        = 5 << 20
	askZipEntries     = 2000
	askZipUnpacked    = 50 << 20
	askZipPartMax     = 20 << 20
	askContentTypeMax = 1 << 20
)

var askMime = map[string]string{
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"html": "text/html; charset=utf-8",
}

// askKindWords names a kind of file for people.
var askKindWords = map[string]string{"xlsx": "Excel sheet", "pptx": "Slides", "html": "Report page"}

// checkAskFile checks a file is what its name says and safe to hand out.
// The error says why not, in words.
func checkAskFile(kind string, body []byte) error {
	switch kind {
	case "html":
		return checkReportHTML(body)
	case "xlsx", "pptx":
		return checkOffice(kind, body)
	}
	return errors.New("Ask keeps Excel sheets, slide decks and report pages only.")
}

// --- report pages ---

// reportTagsRefused are elements a report page may not have: script and
// anything that loads, embeds, submits or redirects.
var reportTagsRefused = map[string]bool{
	"script": true, "iframe": true, "frame": true, "frameset": true, "object": true, "embed": true, "applet": true,
	"base": true, "form": true, "link": true, "portal": true, "meta": false, // meta: only http-equiv is refused
	"animate": true, "set": true, "animatetransform": true, "animatemotion": true, "handler": true, "listener": true,
}

// reportURLAttrs are attributes that hold an address. href and src may be
// a #anchor or a data: image; the others may hold nothing.
var reportURLAttrs = map[string]string{
	"href": "anchor-or-image", "xlink:href": "anchor-or-image", "src": "image", "poster": "image",
	"srcset": "never", "action": "never", "formaction": "never", "ping": "never", "background": "never", "lowsrc": "never",
	"dynsrc": "never", "longdesc": "never", "cite": "never", "codebase": "never", "manifest": "never", "data": "never",
	"archive": "never", "classid": "never", "usemap": "anchor-or-image",
}

// checkReportHTML checks a report page has no script, loads nothing from
// anywhere and cannot redirect: parsed with an HTML tokenizer, every tag
// and attribute, and every inline style.
func checkReportHTML(body []byte) error {
	if len(body) > askHTMLMax {
		return errors.New("the page is over 5 MB.")
	}
	if !utf8.Valid(body) {
		return errors.New("the page is not UTF-8 text.")
	}
	head := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(string(body[:min(len(body), 2048)]), string(rune(0xFEFF)))))
	if !strings.HasPrefix(head, "<!doctype html") && !strings.HasPrefix(head, "<html") {
		return errors.New("the page does not start as an HTML document.")
	}
	z := html.NewTokenizer(bytes.NewReader(body))
	inStyle := false
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return nil
			}
			return errors.New("the page could not be read as HTML.")
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			name := strings.ToLower(tok.Data)
			if reportTagsRefused[name] {
				return fmt.Errorf("the page has a <%s> element, which report pages may not have.", name)
			}
			for _, a := range tok.Attr {
				key := strings.ToLower(a.Key)
				if a.Namespace != "" {
					key = strings.ToLower(a.Namespace) + ":" + key
				}
				if err := checkReportAttr(name, key, a.Val); err != nil {
					return err
				}
			}
			inStyle = name == "style" && tt == html.StartTagToken
		case html.EndTagToken:
			inStyle = false
		case html.TextToken:
			if inStyle {
				if err := checkReportCSS(string(z.Text())); err != nil {
					return err
				}
			}
		}
	}
}

// squash lowercases a value and drops whitespace and control characters,
// as browsers do inside an address ("java\tscript:").
func squash(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, v)
}

func checkReportAttr(tag, key, val string) error {
	if strings.HasPrefix(key, "on") {
		return fmt.Errorf("the page has an event attribute (%s), which report pages may not have.", key)
	}
	v := squash(val)
	if strings.Contains(v, "javascript:") || strings.Contains(v, "vbscript:") {
		return errors.New("the page has a javascript: address.")
	}
	if tag == "meta" && key == "http-equiv" {
		return errors.New("the page has a <meta http-equiv> (such as a refresh), which report pages may not have.")
	}
	if key == "style" {
		return checkReportCSS(val)
	}
	rule, ok := reportURLAttrs[key]
	if !ok {
		return nil
	}
	switch {
	case v == "":
		return nil
	case rule == "never":
		return fmt.Errorf("the page has a %s address, which report pages may not have.", key)
	case strings.HasPrefix(v, "data:image/"):
		return nil
	case rule == "anchor-or-image" && strings.HasPrefix(v, "#"):
		return nil
	}
	return fmt.Errorf("the page links to or loads an address (%s=%q); report pages may hold only #anchors and data: images.", key, shorten(val))
}

// checkReportCSS allows inline style that loads nothing: every url() must
// be a data: image or a #fragment, and no @import, escapes or expressions.
func checkReportCSS(css string) error {
	if strings.Contains(css, `\`) {
		return errors.New("the page's style uses escapes, which report pages may not.")
	}
	c := squash(css)
	for _, bad := range []string{"@import", "expression(", "image-set(", "-moz-binding", "behavior:"} {
		if strings.Contains(c, bad) {
			return fmt.Errorf("the page's style uses %s, which report pages may not.", strings.TrimSuffix(bad, "("))
		}
	}
	for rest := c; ; {
		i := strings.Index(rest, "url(")
		if i < 0 {
			return nil
		}
		rest = rest[i+4:]
		u := strings.TrimLeft(rest, `"'`)
		if !strings.HasPrefix(u, "data:image/") && !strings.HasPrefix(u, "#") {
			return errors.New("the page's style loads an address; report pages may use only data: images.")
		}
	}
}

// --- Office files ---

// officePartRefused names parts an Office file Ask hands out may not have:
// macros, embedded objects and controls, data connections and web
// queries, links to other workbooks, and custom ribbons.
func officePartRefused(name string) string {
	switch {
	case strings.Contains(name, "vbaproject"), strings.Contains(name, "vbadata"):
		return "macros"
	case strings.Contains(name, "/embeddings/"), strings.Contains(name, "oleobject"):
		return "embedded objects"
	case strings.Contains(name, "/activex/"):
		return "ActiveX controls"
	case name == "xl/connections.xml", strings.HasPrefix(name, "xl/querytables/"):
		return "data connections or web queries"
	case strings.HasPrefix(name, "xl/externallinks/"):
		return "links to other workbooks"
	case strings.HasPrefix(name, "customui/"), strings.Contains(name, "/customui/"):
		return "custom ribbons"
	case strings.HasSuffix(name, ".bin") && !strings.Contains(name, "printersettings"):
		return "binary parts"
	}
	return ""
}

// officeFormulaRefused are formula functions and forms that reach outside
// the workbook (or run something) when a sheet is opened.
var officeFormulaRefused = []string{"webservice(", "hyperlink(", "filterxml(", "rtd(", "call(", "register(", "register.id(", "exec(", "dde"}

func checkOffice(kind string, body []byte) error {
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return errors.New("the file is not a valid Office document.")
	}
	if len(zr.File) > askZipEntries {
		return errors.New("the file has too many parts.")
	}
	want := map[string]string{"xlsx": "xl/workbook.xml", "pptx": "ppt/presentation.xml"}[kind]
	var declared uint64
	has := map[string]bool{}
	for _, f := range zr.File {
		name := strings.ToLower(f.Name)
		has[name] = true
		declared += f.UncompressedSize64
		if declared > askZipUnpacked {
			return errors.New("the file unpacks to more than 50 MB.")
		}
		if what := officePartRefused(name); what != "" {
			return fmt.Errorf("the file carries %s, which Ask never hands out.", what)
		}
	}
	if !has["[content_types].xml"] || !has[want] {
		return fmt.Errorf("the file is not a valid %s.", askKindWords[kind])
	}
	// Read every XML part, counting what really comes out.
	var read int64
	for _, f := range zr.File {
		name := strings.ToLower(f.Name)
		if !strings.HasSuffix(name, ".xml") && !strings.HasSuffix(name, ".rels") {
			continue
		}
		limit := int64(askZipPartMax)
		if name == "[content_types].xml" {
			limit = askContentTypeMax
		}
		b, err := readZipEntry(f, min(limit, askZipUnpacked-read))
		if err != nil {
			return errors.New("the file unpacks to more than 50 MB, or a part could not be read.")
		}
		read += int64(len(b))
		low := bytes.ToLower(b)
		switch {
		case name == "[content_types].xml":
			for _, bad := range []string{"macroenabled", "vbaproject", "oleobject", "activex"} {
				if bytes.Contains(low, []byte(bad)) {
					return errors.New("the file declares macros or embedded objects, which Ask never hands out.")
				}
			}
		case strings.HasSuffix(name, ".rels"):
			if err := checkRels(b); err != nil {
				return err
			}
		}
		for _, bad := range []string{"ddelink", "ddeservice", "oleobj", "<control ", ":control "} {
			if bytes.Contains(low, []byte(bad)) {
				return errors.New("the file carries DDE links or embedded objects, which Ask never hands out.")
			}
		}
		if kind == "xlsx" && strings.HasPrefix(name, "xl/worksheets/") && strings.HasSuffix(name, ".xml") {
			if err := checkFormulas(b); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRels refuses any relationship that points outside the file.
func checkRels(b []byte) error {
	d := xml.NewDecoder(bytes.NewReader(b))
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.New("the file has a relationships part that could not be read.")
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "Relationship" {
			continue
		}
		for _, a := range se.Attr {
			if a.Name.Local == "TargetMode" && strings.EqualFold(strings.TrimSpace(a.Value), "External") {
				return errors.New("the file links to something outside it (an external relationship), which Ask never hands out.")
			}
		}
	}
}

// checkFormulas refuses formulas that reach outside the workbook.
func checkFormulas(b []byte) error {
	d := xml.NewDecoder(bytes.NewReader(b))
	inF := false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.New("the file has a sheet that could not be read.")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			inF = t.Name.Local == "f"
		case xml.EndElement:
			inF = false
		case xml.CharData:
			if !inF {
				continue
			}
			f := strings.ToLower(string(t))
			for _, bad := range officeFormulaRefused {
				if strings.Contains(f, bad) {
					return fmt.Errorf("the file has a formula that reaches outside the workbook (%s), which Ask never hands out.", strings.TrimSuffix(bad, "("))
				}
			}
			if strings.Contains(f, "|") || strings.Contains(f, "[") {
				return errors.New("the file has a formula that links to another program or workbook, which Ask never hands out.")
			}
		}
	}
}

func readZipEntry(f *zip.File, max int64) ([]byte, error) {
	if max <= 0 {
		return nil, errors.New("too big")
	}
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

// --- serving ---

// artifactFor loads an artifact of the signed-in member's team, and
// answers 404 or 410 itself when it cannot be shown.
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

// askSiteView is the console page around a report.
type askSiteView struct {
	ID, Name, Made string
}

// askSite shows a report page inside a console page that says it was made
// by AI from the team's data, in a frame with every sandbox flag off.
func (s *Server) askSite(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	if a.Kind != "html" {
		s.message(w, http.StatusNotFound, "Not a report page", "This Ask file is a download, not a page. Open it from its conversation.")
		return
	}
	s.askSeen(r, a, "open")
	st := stateOf(r)
	p := page{Title: "Report: " + a.Name, Account: st.account, CSRF: st.session.CSRF}
	p.AskSite = &askSiteView{ID: a.ID, Name: a.Name, Made: day(a.CreatedAt)}
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.render(w, http.StatusOK, "ask_site", p)
}

// askSiteRaw is the report page itself, for the frame on askSite only. A
// browser that opens it directly (not as a frame) is sent to askSite, so
// the page never stands on the console's address without saying what it
// is.
func (s *Server) askSiteRaw(w http.ResponseWriter, r *http.Request) {
	a, body, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	if a.Kind != "html" {
		s.message(w, http.StatusNotFound, "Not a report page", "This Ask file is a download, not a page.")
		return
	}
	if r.Header.Get("Sec-Fetch-Dest") != "iframe" {
		http.Redirect(w, r, "/ask/sites/"+a.ID, http.StatusSeeOther)
		return
	}
	// Checked again on the way out: a page stored before a rule existed
	// is not shown.
	if err := checkReportHTML(body); err != nil {
		s.message(w, http.StatusGone, "This page can no longer be shown", "It does not meet Ask's rules for report pages: "+err.Error())
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", reportCSP)
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Write(body)
}

// askFileExt is a file name's extension, lowercase.
func askFileExt(name string) string { return strings.ToLower(path.Ext(name)) }
