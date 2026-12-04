package listing

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"
	"testing/fstest"
)

const okSVG = `<?xml version="1.0" encoding="utf-8"?>
<!-- a comment is fine -->
<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 10 10" xml:space="preserve">
  <title>ok</title>
  <defs><linearGradient id="g"><stop offset="0" stop-color="#fff"/></linearGradient><path id="p" d="M0 0h1"/></defs>
  <path style="fill: url(#g); stroke: rgb(1,2,3)" d="M0 0h10v10z"/>
  <use xlink:href="#p"/><use href="#p"/>
  <rect fill="url('#g')" width="1" height="1"/>
</svg>`

func TestCheckSVGAcceptsPlainIcon(t *testing.T) {
	if err := CheckSVG([]byte(okSVG)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSVGRefusesActiveAndExternalContent(t *testing.T) {
	wrap := func(inner string) string {
		return `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink">` + inner + `</svg>`
	}
	cases := map[string]string{
		"script":            wrap(`<script>alert(1)</script>`),
		"script any case":   wrap(`<SCRIPT>alert(1)</SCRIPT>`),
		"foreignObject":     wrap(`<foreignObject><div xmlns="http://www.w3.org/1999/xhtml">x</div></foreignObject>`),
		"image":             wrap(`<image href="https://evil.example/x.png"/>`),
		"style element":     wrap(`<style>@import url(https://evil.example/a.css);</style>`),
		"anchor":            wrap(`<a href="https://evil.example"><path d="M0 0"/></a>`),
		"animate":           wrap(`<animate attributeName="href" to="javascript:alert(1)"/>`),
		"set":               wrap(`<set attributeName="onload" to="alert(1)"/>`),
		"feImage":           wrap(`<filter><feImage href="https://evil.example/x"/></filter>`),
		"onload":            `<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`,
		"onclick upper":     wrap(`<path ONCLICK="alert(1)" d="M0 0"/>`),
		"external use":      wrap(`<use href="https://evil.example/s.svg#a"/>`),
		"external xlink":    wrap(`<use xlink:href="/other.svg#a"/>`),
		"javascript href":   wrap(`<use href="javascript:alert(1)"/>`),
		"data href":         wrap(`<use href="data:image/svg+xml;base64,AAAA"/>`),
		"external url()":    wrap(`<path fill="url(https://evil.example/#g)" d="M0 0"/>`),
		"style url()":       wrap(`<path style="fill:url( 'https://evil.example/x' )" d="M0 0"/>`),
		"style import":      wrap(`<path style="@import 'x'" d="M0 0"/>`),
		"style expression":  wrap(`<path style="width: expression(alert(1))" d="M0 0"/>`),
		"escaped url":       wrap(`<path style="fill: u\72l(https://evil.example)" d="M0 0"/>`),
		"doctype entity":    `<!DOCTYPE svg [<!ENTITY x SYSTEM "file:///etc/passwd">]><svg xmlns="http://www.w3.org/2000/svg">&x;</svg>`,
		"undefined entity":  `<svg xmlns="http://www.w3.org/2000/svg"><title>&x;</title></svg>`,
		"stylesheet pi":     `<?xml-stylesheet href="https://evil.example/a.css"?><svg xmlns="http://www.w3.org/2000/svg"/>`,
		"html root":         `<html><svg xmlns="http://www.w3.org/2000/svg"/></html>`,
		"no namespace":      `<svg><path d="M0 0"/></svg>`,
		"foreign namespace": wrap(`<x:thing xmlns:x="urn:x"/>`),
		"inkscape attr":     `<svg xmlns="http://www.w3.org/2000/svg" xmlns:inkscape="http://www.inkscape.org/namespaces/inkscape" inkscape:version="1"/>`,
		"xlink other":       wrap(`<use xlink:href="#a" xlink:show="new"/>`),
		"two roots":         `<svg xmlns="http://www.w3.org/2000/svg"/><svg xmlns="http://www.w3.org/2000/svg"/>`,
		"text outside":      `<svg xmlns="http://www.w3.org/2000/svg"/>trailing`,
		"not xml":           `<svg xmlns="http://www.w3.org/2000/svg"><path></svg>`,
		"empty":             ``,
		"too big":           wrap(`<title>` + strings.Repeat("a", MaxIcon) + `</title>`),
		"too deep":          wrap(strings.Repeat("<g>", 40) + strings.Repeat("</g>", 40)),
	}
	for name, doc := range cases {
		if err := CheckSVG([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func pngOf(w, h int) []byte {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

func TestCheckFields(t *testing.T) {
	ok := Listing{Icon: "icon.svg", Screenshots: []string{"one.png", "two.webp"}, Publisher: Link{Name: "Hatch Work", URL: "https://example.com"},
		SourceURL: "https://example.com/src", DocsURL: "https://example.com/docs",
		Scan: &Scan{Scanner: "trivy", Date: "2026-12-04", Digest: "sha256:" + strings.Repeat("a", 64)}}
	if ps := Check(&ok); len(ps) != 0 {
		t.Fatalf("good listing: %v", ps)
	}
	bad := []func(l *Listing){
		func(l *Listing) { l.Icon = "../icon.svg" },
		func(l *Listing) { l.Icon = "sub/icon.svg" },
		func(l *Listing) { l.Icon = "icon.png" },
		func(l *Listing) { l.Icon = "/etc/passwd" },
		func(l *Listing) { l.Screenshots = []string{"a.png", "b.png", "c.png", "d.png", "e.png"} },
		func(l *Listing) { l.Screenshots = []string{"a.gif"} },
		func(l *Listing) { l.Screenshots = []string{"a.svg"} },
		func(l *Listing) { l.Screenshots = []string{"a.png", "a.png"} },
		func(l *Listing) { l.Screenshots = []string{"icon.svg"} },
		func(l *Listing) { l.Screenshots = []string{"..png"} },
		func(l *Listing) { l.Publisher.Name = " " },
		func(l *Listing) { l.Publisher.URL = "http://example.com" },
		func(l *Listing) { l.SourceURL = "javascript:alert(1)" },
		func(l *Listing) { l.DocsURL = "https://example.com/\"onmouseover" },
		func(l *Listing) { l.IconCredit = &Link{URL: "https://example.com"} },
		func(l *Listing) { l.Scan.Scanner = "grype" },
		func(l *Listing) { l.Scan.Date = "yesterday" },
		func(l *Listing) { l.Scan.Digest = "latest" },
		func(l *Listing) { l.Scan.High = -1 },
	}
	for i, f := range bad {
		l := ok
		l.Screenshots = append([]string(nil), ok.Screenshots...)
		s := *ok.Scan
		l.Scan = &s
		f(&l)
		if ps := Check(&l); len(ps) == 0 {
			t.Errorf("case %d: accepted %+v", i, l)
		}
	}
}

func TestCheckFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"app/icon.svg":    {Data: []byte(okSVG)},
		"app/one.png":     {Data: pngOf(8, 8)},
		"app/two.webp":    {Data: []byte("RIFF\x00\x00\x00\x00WEBPVP8 \x00\x00\x00\x00")},
		"app/evil.svg":    {Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script/></svg>`)},
		"app/fake.png":    {Data: []byte("GIF89a not a png")},
		"app/fake.webp":   {Data: []byte("RIFF....AVI ")},
		"app/huge.png":    {Data: pngOf(5000, 1)},
		"app/big.png":     {Data: make([]byte, MaxScreenshot+1)},
		"app/bigicon.svg": {Data: []byte(strings.Repeat(" ", MaxIcon+1))},
	}
	good := &Listing{Icon: "icon.svg", Screenshots: []string{"one.png", "two.webp"}, Publisher: Link{Name: "x"}}
	if ps := CheckFiles(fsys, "app", good); len(ps) != 0 {
		t.Fatalf("good files: %v", ps)
	}
	for _, l := range []*Listing{
		{Icon: "missing.svg"},
		{Icon: "evil.svg"},
		{Icon: "bigicon.svg"},
		{Screenshots: []string{"missing.png"}},
		{Screenshots: []string{"fake.png"}},
		{Screenshots: []string{"fake.webp"}},
		{Screenshots: []string{"huge.png"}},
		{Screenshots: []string{"big.png"}},
	} {
		if ps := CheckFiles(fsys, "app", l); len(ps) == 0 {
			t.Errorf("accepted %+v", l)
		}
	}
}

func TestDeclaresOnlyListedFiles(t *testing.T) {
	l := &Listing{Icon: "icon.svg", Screenshots: []string{"one.png"}}
	for _, n := range []string{"icon.svg", "one.png"} {
		if !l.Declares(n) {
			t.Errorf("%s not declared", n)
		}
	}
	for _, n := range []string{"recipe.yaml", "ASSETS.md", "../icon.svg", "", "two.png"} {
		if l.Declares(n) {
			t.Errorf("%s declared", n)
		}
	}
	if ContentType("a.svg") != "image/svg+xml" || ContentType("a.png") != "image/png" || ContentType("a.webp") != "image/webp" || ContentType("a.yaml") != "" {
		t.Error("content types")
	}
}
