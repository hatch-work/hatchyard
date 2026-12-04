package listing

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	svgNS   = "http://www.w3.org/2000/svg"
	xlinkNS = "http://www.w3.org/1999/xlink"
	xmlNS   = "http://www.w3.org/XML/1998/namespace"
	// maxSVGDepth and maxSVGElements stop a file that is small on disk
	// from being costly to draw.
	maxSVGDepth    = 32
	maxSVGElements = 4000
)

// svgElements are the only elements an icon may use: shapes, groups,
// gradients, clips and masks. Everything that can run code, load another
// resource or embed other markup (script, style, foreignObject, image, a,
// iframe, animation, feImage, font-face) is refused.
var svgElements = map[string]bool{
	"svg": true, "g": true, "defs": true, "symbol": true, "use": true, "title": true, "desc": true,
	"path": true, "rect": true, "circle": true, "ellipse": true, "line": true, "polyline": true, "polygon": true,
	"text": true, "tspan": true,
	"linearGradient": true, "radialGradient": true, "stop": true, "clipPath": true, "mask": true, "pattern": true,
	"filter": true, "feGaussianBlur": true, "feOffset": true, "feBlend": true, "feColorMatrix": true,
	"feComposite": true, "feFlood": true, "feMerge": true, "feMergeNode": true,
}

var (
	// urlRe finds url(...) in an attribute or style; only url(#id) is allowed.
	urlRe      = regexp.MustCompile(`(?i)url\s*\(\s*['"]?\s*([^)'"\s]*)`)
	fragmentRe = regexp.MustCompile(`^#[A-Za-z_][A-Za-z0-9_.:-]*$`)
	// badValue are words with no place in an icon's attribute values.
	badValue = []string{"javascript:", "vbscript:", "data:", "expression(", "@import", "behavior:", "-moz-binding"}
)

// CheckSVG reports why data is not a safe icon, or nil. A safe icon is a
// well-formed SVG document whose root is <svg>, with no DOCTYPE or entities,
// only the elements in svgElements, no event handlers (on*), no namespaced
// attributes but xlink:href and xml:space, links (href) only to fragments in
// the same file, and url() only of fragments. Hatchyard serves icons as they
// are only after they pass, and pages draw them with <img>, where SVG never
// runs scripts or loads anything.
func CheckSVG(data []byte) error {
	if len(data) > MaxIcon {
		return fmt.Errorf("is %d bytes; at most %d", len(data), MaxIcon)
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	depth, elements, root := 0, 0, false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("is not well-formed XML: %v", err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			return errors.New("has a DOCTYPE or other directive; icons may not declare entities")
		case xml.ProcInst:
			if t.Target != "xml" {
				return fmt.Errorf("has the processing instruction <?%s?>; only <?xml?> is allowed", t.Target)
			}
		case xml.StartElement:
			elements++
			depth++
			if elements > maxSVGElements {
				return fmt.Errorf("has more than %d elements", maxSVGElements)
			}
			if depth > maxSVGDepth {
				return fmt.Errorf("nests deeper than %d elements", maxSVGDepth)
			}
			if !root {
				if t.Name.Local != "svg" || t.Name.Space != svgNS {
					return fmt.Errorf("must start with <svg xmlns=%q>", svgNS)
				}
				root = true
			} else if depth == 1 {
				return errors.New("has more than one root element")
			}
			if t.Name.Space != svgNS {
				return fmt.Errorf("has the element <%s> from another namespace (%s); remove editor metadata", t.Name.Local, t.Name.Space)
			}
			if !svgElements[t.Name.Local] {
				return fmt.Errorf("has the element <%s>, which icons may not use", t.Name.Local)
			}
			for _, a := range t.Attr {
				if err := checkAttr(t.Name.Local, a); err != nil {
					return err
				}
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return errors.New("has text outside the <svg> element")
			}
			if err := checkValue("text", string(t)); err != nil {
				return err
			}
		}
	}
	if !root {
		return errors.New("has no <svg> element")
	}
	return nil
}

func checkAttr(elem string, a xml.Attr) error {
	name := a.Name.Local
	where := "<" + elem + " " + name + ">"
	switch a.Name.Space {
	case "":
	case "xmlns":
		// xmlns:xlink and the like: only the namespaces icons use.
		if a.Value != svgNS && a.Value != xlinkNS {
			return fmt.Errorf("declares the namespace %s; remove editor metadata", a.Value)
		}
		return nil
	case xlinkNS:
		if name != "href" {
			return fmt.Errorf("has the attribute xlink:%s, which icons may not use", name)
		}
	case xmlNS:
		if name != "space" {
			return fmt.Errorf("has the attribute xml:%s, which icons may not use", name)
		}
		return nil
	default:
		return fmt.Errorf("has the attribute %s from another namespace (%s); remove editor metadata", name, a.Name.Space)
	}
	if name == "xmlns" {
		if a.Value != svgNS {
			return fmt.Errorf("declares the default namespace %s; icons are SVG", a.Value)
		}
		return nil
	}
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "on") {
		return fmt.Errorf("%s is an event handler; icons may not run code", where)
	}
	if lower == "href" || lower == "src" || lower == "action" || lower == "formaction" {
		if !fragmentRe.MatchString(strings.TrimSpace(a.Value)) {
			return fmt.Errorf("%s points outside the file (%q); icons may only link to #ids in themselves", where, a.Value)
		}
		return nil
	}
	return checkValue(where, a.Value)
}

// checkValue refuses url() of anything but a fragment, character escapes
// (which can hide either) and the words in badValue.
func checkValue(where, v string) error {
	low := strings.ToLower(v)
	for _, bad := range badValue {
		if strings.Contains(strings.ReplaceAll(low, " ", ""), bad) {
			return fmt.Errorf("%s contains %q", where, bad)
		}
	}
	if strings.Contains(v, `\`) {
		return fmt.Errorf("%s contains a backslash escape", where)
	}
	for _, m := range urlRe.FindAllStringSubmatch(v, -1) {
		if !fragmentRe.MatchString(m[1]) {
			return fmt.Errorf("%s uses url(%s); icons may only use url(#id) of themselves", where, m[1])
		}
	}
	return nil
}
