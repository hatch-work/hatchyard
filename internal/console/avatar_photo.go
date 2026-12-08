package console

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"image"
	"image/draw"
	_ "image/gif" // decoders the upload may use
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Avatar photos. A person may upload a photo on their account page. The
// console never keeps or serves the uploaded file: it decodes it, crops the
// middle square, scales it to avatarPhotoSide pixels and encodes a new PNG.
// Whatever else the file carried (EXIF location, comments, a second image,
// bytes made to look like HTML) is not in what it stores. The photo is
// served only to the person and their teammates (and site admins).

const (
	avatarPhotoPath = "/account/avatar/photo"
	// maxAvatarUploadBytes caps the whole upload request, form included.
	maxAvatarUploadBytes = 5 << 20
	// The decoded size is checked from the file's header before any pixel
	// is decoded, so a small file that claims a huge image is refused
	// without the memory it would take.
	maxAvatarSide   = 6000
	maxAvatarPixels = 24_000_000
	avatarPhotoSide = 256
)

// errAvatarPhoto is a refusal the person can act on; its text is shown.
type errAvatarPhoto string

func (e errAvatarPhoto) Error() string { return string(e) }

const (
	errPhotoFormat = errAvatarPhoto("That file is not a photo the console can read. Upload a JPEG, PNG, WebP or GIF.")
	errPhotoBig    = errAvatarPhoto("That photo is too large. Upload one under 5 MB and at most 6000 pixels on a side.")
	errPhotoSmall  = errAvatarPhoto("That photo is too small. Upload one at least 64 pixels on a side.")
)

// processAvatarPhoto turns an uploaded file into the PNG the console keeps.
func processAvatarPhoto(data []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errPhotoFormat
	}
	switch format {
	case "jpeg", "png", "gif", "webp":
	default:
		return nil, errPhotoFormat
	}
	if cfg.Width > maxAvatarSide || cfg.Height > maxAvatarSide || cfg.Width*cfg.Height > maxAvatarPixels {
		return nil, errPhotoBig
	}
	if cfg.Width < 64 || cfg.Height < 64 {
		return nil, errPhotoSmall
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errPhotoFormat
	}
	if format == "jpeg" {
		src = applyOrientation(src, jpegOrientation(data))
	}
	// The middle square, scaled down.
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	crop := image.Rect(0, 0, side, side).Add(image.Pt(b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2))
	out := image.NewRGBA(image.Rect(0, 0, avatarPhotoSide, avatarPhotoSide))
	// A transparent photo is shown on white, so it looks the same in both
	// themes.
	draw.Draw(out, out.Bounds(), image.White, image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(out, out.Bounds(), src, crop, draw.Over, nil)
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// jpegOrientation reads the EXIF orientation (1 to 8) of a JPEG, so a phone
// photo taken sideways is shown upright. Anything it cannot read is 1. It
// only walks the file's own length fields, each checked against the data.
func jpegOrientation(d []byte) int {
	if len(d) < 4 || d[0] != 0xFF || d[1] != 0xD8 {
		return 1
	}
	for i := 2; i+4 <= len(d); {
		if d[i] != 0xFF {
			return 1
		}
		marker := d[i+1]
		if marker == 0xDA || marker == 0xD9 { // image data starts: no EXIF before it
			return 1
		}
		n := int(binary.BigEndian.Uint16(d[i+2:]))
		if n < 2 || i+2+n > len(d) {
			return 1
		}
		seg := d[i+4 : i+2+n]
		if marker == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return tiffOrientation(seg[6:])
		}
		i += 2 + n
	}
	return 1
}

func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	off := int(bo.Uint32(t[4:]))
	if off < 8 || off+2 > len(t) {
		return 1
	}
	count := int(bo.Uint16(t[off:]))
	for k := 0; k < count; k++ {
		e := off + 2 + 12*k
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:]) == 0x0112 {
			if v := int(bo.Uint16(t[e+8:])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// applyOrientation turns src upright for an EXIF orientation.
func applyOrientation(src image.Image, o int) image.Image {
	if o <= 1 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	ow, oh := w, h
	if o >= 5 {
		ow, oh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			dst.Set(dx, dy, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

// uploadAvatarPhoto takes the photo from the account page's upload form.
// The form's CSRF field is checked before this runs (sessionAndCSRF reads
// this one path's multipart form, capped at maxAvatarUploadBytes).
func (s *Server) uploadAvatarPhoto(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	f, _, err := r.FormFile("photo")
	if err != nil {
		s.renderAccount(w, r, http.StatusBadRequest, "Choose a photo to upload. Nothing was changed.", "")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAvatarUploadBytes+1))
	if err != nil || len(data) > maxAvatarUploadBytes {
		s.renderAccount(w, r, http.StatusBadRequest, string(errPhotoBig)+" Nothing was changed.", "")
		return
	}
	out, err := processAvatarPhoto(data)
	if err != nil {
		var msg errAvatarPhoto
		if !errors.As(err, &msg) {
			panic(err)
		}
		s.renderAccount(w, r, http.StatusBadRequest, string(msg)+" Nothing was changed.", "")
		return
	}
	sum := sha256.Sum256(out)
	version := hex.EncodeToString(sum[:6])
	if err := s.store.SetAvatarPhoto(st.account.ID, out, version, s.now()); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "avatar_photo_uploaded", "")
	acct := *st.account
	acct.AvatarPhoto, acct.AvatarStyle = version, photoStyle
	st.account = &acct
	s.renderAccount(w, r, http.StatusOK, "", "Your photo is saved. It is now your avatar.")
}

// removeAvatarPhoto deletes the person's photo; their avatar goes back to
// their initials in their colour.
func (s *Server) removeAvatarPhoto(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	if err := s.store.RemoveAvatarPhoto(st.account.ID); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "avatar_photo_removed", "")
	acct := *st.account
	if acct.AvatarStyle == photoStyle {
		acct.AvatarStyle = defaultAvatarStyle
	}
	acct.AvatarPhoto = ""
	st.account = &acct
	s.renderAccount(w, r, http.StatusOK, "", "Your photo is removed.")
}

// avatarPhoto serves a person's photo, as the PNG the console made, to that
// person, to members of their team and to site admins. Anyone else gets the
// same 404 as for an account with no photo, so the address says nothing
// about who has one.
func (s *Server) avatarPhoto(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	name := r.PathValue("file")
	idText, ok := strings.CutSuffix(name, ".png")
	id, err := strconv.ParseInt(idText, 10, 64)
	if !ok || err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
		http.NotFound(w, r)
		return
	}
	if !s.maySeeAvatar(st.account, id) {
		http.NotFound(w, r)
		return
	}
	data, version, err := s.store.AvatarPhoto(id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		panic(err)
	}
	h := w.Header()
	h.Set("Content-Type", "image/png")
	h.Set("Content-Disposition", "inline")
	if r.URL.Query().Get("v") == version {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
	w.Write(data)
}

// maySeeAvatar reports whether viewer may see account id's photo: it is their
// own, they are in the same team, or the viewer is a site admin.
func (s *Server) maySeeAvatar(viewer *Account, id int64) bool {
	if viewer.ID == id || viewer.Admin {
		return true
	}
	mine, err := s.store.MembershipOf(viewer.ID)
	if err != nil {
		return false
	}
	theirs, err := s.store.MembershipOf(id)
	if err != nil {
		return false
	}
	return mine.TeamID == theirs.TeamID
}

// SetAvatarPhoto stores the account's photo and makes it the avatar.
func (s *Store) SetAvatarPhoto(accountID int64, png []byte, version string, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE accounts SET avatar_photo = ?, avatar_style = ? WHERE id = ?`, version, photoStyle, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`INSERT INTO avatar_photos (account_id, png, created_at) VALUES (?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET png = excluded.png, created_at = excluded.created_at`, accountID, png, ts(now)); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveAvatarPhoto deletes the account's photo. An avatar showing it goes
// back to the default style.
func (s *Store) RemoveAvatarPhoto(accountID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM avatar_photos WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE accounts SET avatar_photo = '',
		avatar_style = CASE avatar_style WHEN ? THEN ? ELSE avatar_style END WHERE id = ?`, photoStyle, defaultAvatarStyle, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// AvatarPhoto returns the account's photo and its version, or ErrNotFound.
func (s *Store) AvatarPhoto(accountID int64) ([]byte, string, error) {
	var data []byte
	var version string
	err := s.db.QueryRow(`SELECT p.png, a.avatar_photo FROM avatar_photos p JOIN accounts a ON a.id = p.account_id
		WHERE p.account_id = ? AND a.avatar_photo != ''`, accountID).Scan(&data, &version)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	return data, version, nil
}
