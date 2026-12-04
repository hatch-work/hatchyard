// Package listing is what the marketplace shows about a recipe or a
// platform bundle beyond running it: its icon, screenshots, publisher,
// licence, links and image scan. Icons and screenshots are files next to
// the recipe or bundle, embedded in the binary and served by the console
// itself (its Content-Security-Policy is default-src 'self'), so a listing
// never points the browser at another site.
//
// Check validates the fields, CheckFiles the files they name. An icon is SVG
// only and passes CheckSVG; a screenshot is PNG or WebP. Both have size caps.
package listing

import (
	"bytes"
	"fmt"
	"image/png"
	"io/fs"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Caps on listing files.
const (
	MaxIcon           = 64 << 10 // bytes
	MaxScreenshot     = 1 << 20  // bytes
	MaxScreenshots    = 4
	MaxScreenshotSide = 4096 // pixels
)

// Listing is the listing: block of a recipe or bundle manifest.
type Listing struct {
	// Icon is an SVG file in the recipe's folder, such as icon.svg.
	Icon string `yaml:"icon"`
	// IconCredit is the attribution an icon's licence asks for (CC BY-SA,
	// for example); shown next to the icon on the app's page.
	IconCredit *Link `yaml:"icon_credit"`
	// Screenshots are PNG or WebP files in the recipe's folder, at most 4.
	Screenshots []string `yaml:"screenshots"`
	// Publisher is who maintains the recipe (not the upstream project).
	Publisher Link `yaml:"publisher"`
	// Verified is honoured only for recipes shipped in the Hatchyard
	// binary (and, later, the signed index); see recipes.Recipe.Verified.
	Verified bool `yaml:"verified"`
	// SourceURL is the upstream project's source code.
	SourceURL string `yaml:"source_url"`
	// License is the upstream licence as the listing shows it, when the
	// SPDX id alone would mislead (a licence with extra terms, say).
	License string `yaml:"license"`
	// DocsURL is the upstream project's documentation.
	DocsURL string `yaml:"docs_url"`
	// Scan is the last image scan, filled in by CI. Absent means the image
	// has not been scanned yet, and the console says so.
	Scan *Scan `yaml:"scan"`
}

// Link is a name with an optional https address.
type Link struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
}

// Scan is one vulnerability scan of the recipe's pinned image.
type Scan struct {
	Scanner  string `yaml:"scanner"` // trivy
	Date     string `yaml:"date"`    // YYYY-MM-DD
	Digest   string `yaml:"digest"`  // sha256:<64 hex>, the digest scanned
	Critical int    `yaml:"critical"`
	High     int    `yaml:"high"`
	Medium   int    `yaml:"medium"`
	Low      int    `yaml:"low"`
}

// Problem is one broken listing rule. Loc is the field below listing:, such
// as ["screenshots", "1"].
type Problem struct {
	Loc []string
	Msg string
}

var (
	fileRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// Scanners are the scanners a scan may name.
var Scanners = map[string]bool{"trivy": true}

// Check validates the listing's fields. It reads no files.
func Check(l *Listing) []Problem {
	var ps []Problem
	add := func(msg string, loc ...string) { ps = append(ps, Problem{Loc: loc, Msg: msg}) }
	if l.Icon != "" {
		if msg := fileProblem(l.Icon); msg != "" {
			add("icon "+msg, "icon")
		} else if path.Ext(l.Icon) != ".svg" {
			add(fmt.Sprintf("icon %q must be an .svg file; raster icons blur and cannot be checked as easily", l.Icon), "icon")
		}
	}
	if c := l.IconCredit; c != nil {
		if strings.TrimSpace(c.Name) == "" {
			add("icon_credit needs a name: the attribution the icon's licence asks for", "icon_credit", "name")
		}
		if c.URL != "" && !httpsURL(c.URL) {
			add(fmt.Sprintf("icon_credit url %q must be an https address", c.URL), "icon_credit", "url")
		}
	}
	if len(l.Screenshots) > MaxScreenshots {
		add(fmt.Sprintf("%d screenshots; at most %d", len(l.Screenshots), MaxScreenshots), "screenshots")
	}
	seen := map[string]bool{}
	for i, s := range l.Screenshots {
		loc := []string{"screenshots", strconv.Itoa(i)}
		if msg := fileProblem(s); msg != "" {
			add("screenshot "+msg, loc...)
			continue
		}
		if ext := path.Ext(s); ext != ".png" && ext != ".webp" {
			add(fmt.Sprintf("screenshot %q must be a .png or .webp file", s), loc...)
		}
		if seen[s] || s == l.Icon {
			add(fmt.Sprintf("%q is listed more than once", s), loc...)
		}
		seen[s] = true
	}
	if strings.TrimSpace(l.Publisher.Name) == "" {
		add("publisher needs a name: who maintains this listing", "publisher", "name")
	}
	if l.Publisher.URL != "" && !httpsURL(l.Publisher.URL) {
		add(fmt.Sprintf("publisher url %q must be an https address", l.Publisher.URL), "publisher", "url")
	}
	for _, f := range []struct{ key, v string }{{"source_url", l.SourceURL}, {"docs_url", l.DocsURL}} {
		if f.v != "" && !httpsURL(f.v) {
			add(fmt.Sprintf("%s %q must be an https address", f.key, f.v), f.key)
		}
	}
	if s := l.Scan; s != nil {
		if !Scanners[s.Scanner] {
			add(fmt.Sprintf("scan scanner %q is not one Hatchyard reads; use trivy", s.Scanner), "scan", "scanner")
		}
		if _, err := time.Parse(time.DateOnly, s.Date); err != nil {
			add(fmt.Sprintf("scan date %q must be YYYY-MM-DD", s.Date), "scan", "date")
		}
		if !digestRe.MatchString(s.Digest) {
			add(fmt.Sprintf("scan digest %q must be sha256:<64 hex>, the digest that was scanned", s.Digest), "scan", "digest")
		}
		for _, n := range []struct {
			key string
			v   int
		}{{"critical", s.Critical}, {"high", s.High}, {"medium", s.Medium}, {"low", s.Low}} {
			if n.v < 0 {
				add(fmt.Sprintf("scan %s may not be negative", n.key), "scan", n.key)
			}
		}
	}
	return ps
}

// fileProblem says what is wrong with a listing file name, or "".
func fileProblem(name string) string {
	if !fileRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Sprintf("%q must be a plain file name in the same folder: lower-case letters, digits, dots, dashes and underscores", name)
	}
	return ""
}

func httpsURL(u string) bool {
	return strings.HasPrefix(u, "https://") && len(u) > len("https://") && !strings.ContainsAny(u, " \t\r\n\"'<>`")
}

// Files are the files the listing names: the icon first, then screenshots.
func (l *Listing) Files() []string {
	var out []string
	if l.Icon != "" {
		out = append(out, l.Icon)
	}
	return append(out, l.Screenshots...)
}

// Declares reports whether name is one of the listing's files.
func (l *Listing) Declares(name string) bool {
	for _, f := range l.Files() {
		if f == name {
			return true
		}
	}
	return false
}

// ContentType is the type a listing file is served with, or "" for a name
// that is not a listing file.
func ContentType(name string) string {
	switch path.Ext(name) {
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	}
	return ""
}

// CheckFiles reads each file the listing names from dir in fsys and checks
// it: present, within its size cap, an icon that passes CheckSVG and
// screenshots that really are PNG or WebP. Call it after Check.
func CheckFiles(fsys fs.FS, dir string, l *Listing) []Problem {
	var ps []Problem
	if l.Icon != "" && fileProblem(l.Icon) == "" && path.Ext(l.Icon) == ".svg" {
		data, err := fs.ReadFile(fsys, path.Join(dir, l.Icon))
		switch {
		case err != nil:
			ps = append(ps, Problem{Loc: []string{"icon"}, Msg: fmt.Sprintf("icon %q is not in the folder", l.Icon)})
		case len(data) > MaxIcon:
			ps = append(ps, Problem{Loc: []string{"icon"}, Msg: fmt.Sprintf("icon %q is %d bytes; at most %d", l.Icon, len(data), MaxIcon)})
		default:
			if err := CheckSVG(data); err != nil {
				ps = append(ps, Problem{Loc: []string{"icon"}, Msg: fmt.Sprintf("icon %q: %v", l.Icon, err)})
			}
		}
	}
	for i, s := range l.Screenshots {
		if fileProblem(s) != "" || ContentType(s) == "" || path.Ext(s) == ".svg" {
			continue
		}
		loc := []string{"screenshots", strconv.Itoa(i)}
		data, err := fs.ReadFile(fsys, path.Join(dir, s))
		switch {
		case err != nil:
			ps = append(ps, Problem{Loc: loc, Msg: fmt.Sprintf("screenshot %q is not in the folder", s)})
		case len(data) > MaxScreenshot:
			ps = append(ps, Problem{Loc: loc, Msg: fmt.Sprintf("screenshot %q is %d bytes; at most %d", s, len(data), MaxScreenshot)})
		default:
			if err := checkRaster(s, data); err != nil {
				ps = append(ps, Problem{Loc: loc, Msg: fmt.Sprintf("screenshot %q: %v", s, err)})
			}
		}
	}
	return ps
}

// checkRaster checks that data is the image its extension says.
func checkRaster(name string, data []byte) error {
	switch path.Ext(name) {
	case ".png":
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("is not a PNG image")
		}
		if cfg.Width > MaxScreenshotSide || cfg.Height > MaxScreenshotSide {
			return fmt.Errorf("is %dx%d pixels; at most %d on a side", cfg.Width, cfg.Height, MaxScreenshotSide)
		}
	case ".webp":
		w, h, err := webpSize(data)
		if err != nil {
			return err
		}
		if w > MaxScreenshotSide || h > MaxScreenshotSide {
			return fmt.Errorf("is %dx%d pixels; at most %d on a side", w, h, MaxScreenshotSide)
		}
	}
	return nil
}

// webpSize reads a WebP file's width and height from its first chunk: VP8
// (lossy), VP8L (lossless) or VP8X (extended, the canvas size). Anything
// it cannot parse, including a RIFF size that does not match the file, is
// refused, so a file cannot hide a huge canvas behind a header we skip.
func webpSize(data []byte) (int, int, error) {
	bad := fmt.Errorf("is not a WebP image Hatchyard can read")
	if len(data) < 20 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, bad
	}
	if int(le32(data[4:8]))+8 != len(data) {
		return 0, 0, fmt.Errorf("is not a complete WebP image: its header says %d bytes, the file has %d", int(le32(data[4:8]))+8, len(data))
	}
	chunk, size := string(data[12:16]), int(le32(data[16:20]))
	body := data[20:]
	if size > len(body) {
		return 0, 0, bad
	}
	var w, h int
	switch chunk {
	case "VP8 ":
		// 3-byte frame tag, start code 9d 01 2a, then 14-bit width and height.
		if size < 10 || body[3] != 0x9d || body[4] != 0x01 || body[5] != 0x2a {
			return 0, 0, bad
		}
		w = int(le16(body[6:8]) & 0x3fff)
		h = int(le16(body[8:10]) & 0x3fff)
	case "VP8L":
		// Signature 0x2f, then width-1 and height-1 in 14 bits each.
		if size < 5 || body[0] != 0x2f {
			return 0, 0, bad
		}
		bits := le32(body[1:5])
		w = int(bits&0x3fff) + 1
		h = int((bits>>14)&0x3fff) + 1
	case "VP8X":
		// Flags, 3 reserved bytes, then canvas width-1 and height-1 in 24 bits.
		if size < 10 {
			return 0, 0, bad
		}
		w = int(le24(body[4:7])) + 1
		h = int(le24(body[7:10])) + 1
	default:
		return 0, 0, bad
	}
	if w == 0 || h == 0 {
		return 0, 0, bad
	}
	return w, h, nil
}

func le16(b []byte) uint32 { return uint32(b[0]) | uint32(b[1])<<8 }
func le24(b []byte) uint32 { return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 }
func le32(b []byte) uint32 { return le24(b) | uint32(b[3])<<24 }

// HTTPSURL reports whether u is an https address with nothing in it that
// could break out of an attribute.
func HTTPSURL(u string) bool { return httpsURL(u) }
