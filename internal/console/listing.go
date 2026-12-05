package console

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"time"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// assetCSP is the policy on an icon or screenshot response. Pages draw
// them with <img>, where an SVG never runs scripts or loads anything; this
// covers someone opening the file itself. Inline style attributes are
// allowed because icons use them for their colours.
const assetCSP = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; sandbox"

// assetHashes maps "<recipe>/<file>" and "tools/<bundle>/<file>" to a short
// hash of the file, put in the file's address so a new release's icon is a
// new address and the old one can be cached for good.
func (s *Server) loadAssetHashes() error {
	s.assetHashes = map[string]string{}
	for name, rec := range s.recipes {
		if rec.Listing == nil {
			continue
		}
		for _, f := range rec.Listing.Files() {
			data, err := recipes.ListingFile(recipesfs.FS, rec, f)
			if err != nil {
				return err
			}
			s.assetHashes[name+"/"+f] = shortHash(data)
		}
	}
	for _, n := range s.catalog.Names() {
		m, _, err := s.catalog.Get(n)
		if err != nil {
			return err
		}
		if m.Listing == nil {
			continue
		}
		for _, f := range m.Listing.Files() {
			data, err := s.catalog.ListingFile(n, f)
			if err != nil {
				return err
			}
			s.assetHashes["tools/"+n+"/"+f] = shortHash(data)
		}
	}
	for name, t := range s.tmpls {
		if t.Listing == nil {
			continue
		}
		for _, f := range t.Listing.Files() {
			data, err := fs.ReadFile(templatesfs.FS, path.Join(name, f))
			if err != nil {
				return err
			}
			s.assetHashes["templates/"+name+"/"+f] = shortHash(data)
		}
	}
	return nil
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

// assetURL is the address of a listing file, or "" when it has none.
func (s *Server) assetURL(key string) string {
	h, ok := s.assetHashes[key]
	if !ok {
		return ""
	}
	return "/marketplace/assets/" + key + "?v=" + h
}

// recipeAsset serves a recipe's icon or screenshot from the binary. Only
// the files the recipe's listing declares are served; anything else, a path
// with dots or slashes included, is a 404.
func (s *Server) recipeAsset(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.recipes[r.PathValue("recipe")]
	if !ok {
		s.assetNotFound(w)
		return
	}
	name := r.PathValue("file")
	data, err := recipes.ListingFile(recipesfs.FS, rec, name)
	if err != nil {
		s.assetNotFound(w)
		return
	}
	serveAsset(w, r, name, data)
}

// toolAsset serves a platform tool's icon from the binary.
func (s *Server) toolAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	data, err := s.catalog.ListingFile(r.PathValue("bundle"), name)
	if err != nil {
		s.assetNotFound(w)
		return
	}
	serveAsset(w, r, name, data)
}

// templateAsset serves a shipped template's icon from the binary. Like a
// recipe's, only the files its listing declares are served.
func (s *Server) templateAsset(w http.ResponseWriter, r *http.Request) {
	t, ok := s.tmpls[r.PathValue("template")]
	name := r.PathValue("file")
	if !ok || t.Listing == nil || !t.Listing.Declares(name) || listing.ContentType(name) == "" {
		s.assetNotFound(w)
		return
	}
	data, err := fs.ReadFile(templatesfs.FS, path.Join(t.Name, name))
	if err != nil {
		s.assetNotFound(w)
		return
	}
	serveAsset(w, r, name, data)
}

func (s *Server) assetNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
}

func serveAsset(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	h := w.Header()
	h.Set("Content-Type", listing.ContentType(name))
	h.Set("Content-Security-Policy", assetCSP)
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("ETag", `"`+shortHash(data)+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}
