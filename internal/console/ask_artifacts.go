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
	// Raw-text elements the tokenizer does not look into, which a browser
	// without script parses as markup.
	"noscript": true, "noembed": true, "noframes": true, "xmp": true, "plaintext": true, "textarea": true,
}

// reportURLAttrs are attributes that hold an address. href may only be a
// #anchor; src only a PNG, JPEG or GIF data: image on <img>; the others may
// hold nothing.
var reportURLAttrs = map[string]string{
	"href": "anchor", "xlink:href": "anchor", "usemap": "anchor", "src": "image",
	"poster": "never", "srcset": "never", "action": "never", "formaction": "never", "ping": "never", "background": "never", "lowsrc": "never",
	"dynsrc": "never", "longdesc": "never", "cite": "never", "codebase": "never", "manifest": "never", "data": "never",
	"archive": "never", "classid": "never",
}

// reportImage reports whether a squashed value is a data: image Ask allows:
// PNG, JPEG or GIF, never SVG (which can carry script and links).
func reportImage(v string) bool {
	for _, p := range []string{"data:image/png", "data:image/jpeg", "data:image/jpg", "data:image/gif"} {
		if strings.HasPrefix(v, p+";") || strings.HasPrefix(v, p+",") {
			return true
		}
	}
	return false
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
	foreign := 0 // depth inside <svg> or <math>, where <style> holds markup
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
			if name == "style" && foreign > 0 {
				return errors.New("the page has a <style> inside an SVG or MathML drawing, which report pages may not have; put styles in the page's head.")
			}
			if (name == "svg" || name == "math") && tt == html.StartTagToken {
				foreign++
			}
			for _, a := range tok.Attr {
				key := strings.ToLower(a.Key)
				if a.Namespace != "" {
					key = strings.ToLower(a.Namespace) + ":" + key
				}
				if strings.Contains(squash(a.Val), "data:image/svg") {
					return errors.New("the page has an SVG data: address; draw charts as inline SVG instead.")
				}
				if err := checkReportAttr(name, key, a.Val); err != nil {
					return err
				}
			}
			inStyle = name == "style" && tt == html.StartTagToken
		case html.EndTagToken:
			inStyle = false
			if n, _ := z.TagName(); (string(n) == "svg" || string(n) == "math") && foreign > 0 {
				foreign--
			}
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
	case rule == "anchor" && strings.HasPrefix(v, "#"):
		return nil
	case rule == "image" && tag == "img" && reportImage(v):
		return nil
	}
	return fmt.Errorf("the page links to or loads an address (%s=%q); report pages may hold only #anchors and PNG, JPEG or GIF data: images on <img>.", key, shorten(val))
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
		if !reportImage(u) && !strings.HasPrefix(u, "#") {
			return errors.New("the page's style loads an address; report pages may use only PNG, JPEG or GIF data: images.")
		}
	}
}

// --- Office files ---

// Ask checks the sandbox's Office file strictly rather than rebuilding it:
// rebuilding in Go would drop the charts and formatting that are the point
// of the file. Every part is read; part names, content types and every
// place a formula can live are allowlisted or scanned.

// officePartExts are the only part extensions an Office file Ask hands
// out may have. A part with none is refused too: Office finds parts by
// relationship and content type, so a worksheet could hide as "sheet1.dat".
var officePartExts = map[string]bool{".xml": true, ".rels": true, ".png": true, ".jpeg": true, ".jpg": true, ".gif": true}

// officePartRefused names parts an Office file Ask hands out may not have,
// by name: macros, embedded objects and controls, data connections and web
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
	}
	return ""
}

// officeTypeRefused are words in a declared content type that mark a part
// Ask never hands out, whatever the part is called.
var officeTypeRefused = []string{"ddelink", "externallink", "connections", "querytable", "oleobject", "activex", "control", "vbaproject", "macroenabled", "ms-office", "ms-excel", "binary", "printersettings"}

// officeTypeOK reports whether a declared content type is one Ask hands
// out: Office Open XML parts, plain XML and the image types above.
func officeTypeOK(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	for _, bad := range officeTypeRefused {
		if strings.Contains(ct, bad) {
			return false
		}
	}
	switch ct {
	case "application/xml", "text/xml", "image/png", "image/jpeg", "image/gif":
		return true
	}
	return strings.HasPrefix(ct, "application/vnd.openxmlformats-")
}

// officeFormulaElems are the elements whose text is a formula: cells (f,
// also chart references c:f and extension xm:f), defined names,
// conditional formats (formula) and data validation (formula1, formula2).
var officeFormulaElems = map[string]bool{"f": true, "formula": true, "formula1": true, "formula2": true, "definedname": true}

// officeFormulaRefused are formula functions that reach outside the
// workbook (or run something) when a sheet is opened.
var officeFormulaRefused = []string{"webservice(", "hyperlink(", "filterxml(", "rtd(", "call(", "register(", "register.id(", "exec("}

func checkOffice(kind string, body []byte) error {
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return errors.New("the file is not a valid Office document.")
	}
	if len(zr.File) > askZipEntries {
		return errors.New("the file has too many parts.")
	}
	want := map[string]string{"xlsx": "xl/workbook.xml", "pptx": "ppt/presentation.xml"}[kind]
	has := map[string]bool{}
	for _, f := range zr.File {
		name := strings.ToLower(f.Name)
		if strings.HasSuffix(name, "/") {
			continue // a folder entry
		}
		has[name] = true
		if what := officePartRefused(name); what != "" {
			return fmt.Errorf("the file carries %s, which Ask never hands out.", what)
		}
		if name != "[content_types].xml" && !officePartExts[path.Ext(name)] {
			return fmt.Errorf("the file has a part Ask does not hand out (%s); only XML parts and PNG, JPEG or GIF pictures are allowed.", shorten(f.Name))
		}
	}
	if !has["[content_types].xml"] || !has[want] {
		return fmt.Errorf("the file is not a valid %s.", askKindWords[kind])
	}
	// Read every part, counting what really comes out.
	var read int64
	for _, f := range zr.File {
		name := strings.ToLower(f.Name)
		if strings.HasSuffix(name, "/") {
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
		ext := path.Ext(name)
		if ext != ".xml" && ext != ".rels" {
			continue // a picture: never opened as anything else
		}
		low := bytes.ToLower(b)
		for _, bad := range []string{"ddelink", "ddeservice", "oleobj", "<control ", ":control ", "externalreference", "webpublish"} {
			if bytes.Contains(low, []byte(bad)) {
				return errors.New("the file carries DDE links, links to other workbooks or embedded objects, which Ask never hands out.")
			}
		}
		if err := checkOfficeXML(name, b); err != nil {
			return err
		}
	}
	return nil
}

// checkOfficeXML reads one XML part: the content types must all be
// allowed, no relationship may point outside the file, and no formula
// anywhere may reach outside the workbook.
func checkOfficeXML(name string, b []byte) error {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	var in string // the formula element being read, if any
	var text strings.Builder
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the file has a part that could not be read (%s).", shorten(name))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if name == "[content_types].xml" && (local == "default" || local == "override") {
				for _, a := range t.Attr {
					if a.Name.Local == "ContentType" && !officeTypeOK(a.Value) {
						return fmt.Errorf("the file declares a part type Ask never hands out (%s).", shorten(a.Value))
					}
				}
			}
			if local == "relationship" {
				for _, a := range t.Attr {
					if a.Name.Local == "TargetMode" && strings.EqualFold(strings.TrimSpace(a.Value), "External") {
						return errors.New("the file links to something outside it (an external relationship), which Ask never hands out.")
					}
				}
			}
			if officeFormulaElems[local] {
				in = local
				text.Reset()
			}
		case xml.CharData:
			if in != "" {
				text.Write(t)
			}
		case xml.EndElement:
			if in != "" && strings.ToLower(t.Name.Local) == in {
				if err := checkFormula(text.String()); err != nil {
					return err
				}
				in = ""
			}
		}
	}
}

// checkFormula refuses a formula that reaches outside the workbook: web
// and DDE functions, calls into code, DDE references (program|topic!item)
// and references to other workbooks ([1]Sheet!A1).
func checkFormula(f string) error {
	f = strings.ToLower(f)
	for _, bad := range officeFormulaRefused {
		if strings.Contains(f, bad) {
			return fmt.Errorf("the file has a formula that reaches outside the workbook (%s), which Ask never hands out.", strings.TrimSuffix(bad, "("))
		}
	}
	if strings.Contains(f, "|") || strings.Contains(f, "[") {
		return errors.New("the file has a formula that links to another program or workbook, which Ask never hands out.")
	}
	return nil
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
