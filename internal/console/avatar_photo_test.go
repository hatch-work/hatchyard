package console

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testPhoto is a w x h PNG: left half red, right half blue.
func testPhoto(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{0, 0, 255, 255}
			if x < w/2 {
				c = color.RGBA{255, 0, 0, 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// jpegWithExif is a JPEG of testPhoto with an EXIF segment holding the
// orientation and a marker string standing in for a location.
func jpegWithExif(t *testing.T, w, h, orientation int, marker string) []byte {
	t.Helper()
	src, err := png.Decode(bytes.NewReader(testPhoto(t, w, h)))
	if err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, src, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	// TIFF, little endian: one IFD entry, Orientation (0x0112), SHORT.
	tiff := []byte("II*\x00\x08\x00\x00\x00")
	tiff = binary.LittleEndian.AppendUint16(tiff, 1)
	tiff = binary.LittleEndian.AppendUint16(tiff, 0x0112)
	tiff = binary.LittleEndian.AppendUint16(tiff, 3)
	tiff = binary.LittleEndian.AppendUint32(tiff, 1)
	tiff = binary.LittleEndian.AppendUint16(tiff, uint16(orientation))
	tiff = append(tiff, 0, 0, 0, 0, 0, 0)
	tiff = append(tiff, marker...)
	seg := append([]byte("Exif\x00\x00"), tiff...)
	app1 := []byte{0xFF, 0xE1}
	app1 = binary.BigEndian.AppendUint16(app1, uint16(len(seg)+2))
	app1 = append(app1, seg...)
	d := plain.Bytes()
	out := append([]byte{}, d[:2]...) // SOI
	out = append(out, app1...)
	return append(out, d[2:]...)
}

func decodeJPEG(t *testing.T, b []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("the stored photo is not a JPEG: %v", err)
	}
	return img
}

func isRed(c color.Color) bool {
	r, g, b, _ := c.RGBA()
	return r > 0xC000 && g < 0x4000 && b < 0x4000
}

// The stored photo is the console's own 256x256 JPEG: the middle square of
// the upload, upright, with nothing else from the file.
func TestProcessAvatarPhoto(t *testing.T) {
	out, err := processAvatarPhoto(testPhoto(t, 400, 200))
	if err != nil {
		t.Fatal(err)
	}
	img := decodeJPEG(t, out)
	if b := img.Bounds(); b.Dx() != avatarPhotoSide || b.Dy() != avatarPhotoSide {
		t.Fatalf("stored photo is %v, want %dx%d", b, avatarPhotoSide, avatarPhotoSide)
	}
	// The middle 200x200 of a 400-wide image is half red, half blue.
	if !isRed(img.At(10, 128)) || isRed(img.At(245, 128)) {
		t.Error("the photo was not cropped to its middle square")
	}

	// A phone photo taken sideways (orientation 6: turn right) comes out
	// upright: the source's left half (red) becomes the top. Its EXIF,
	// standing in for a location, is gone.
	marker := "GPS-SECRET-PLACE"
	out, err = processAvatarPhoto(jpegWithExif(t, 300, 300, 6, marker))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte(marker)) || bytes.Contains(out, []byte("Exif")) {
		t.Error("the stored photo still carries the upload's EXIF")
	}
	img = decodeJPEG(t, out)
	if !isRed(img.At(128, 20)) || isRed(img.At(128, 235)) {
		t.Error("an EXIF orientation 6 photo was not turned upright")
	}

	// A photo full of fine detail still fits the stored cap.
	noisy := image.NewRGBA(image.Rect(0, 0, 1000, 1000))
	seed := uint32(1)
	for i := range noisy.Pix {
		seed = seed*1664525 + 1013904223
		noisy.Pix[i] = byte(seed >> 24)
	}
	var nb bytes.Buffer
	png.Encode(&nb, noisy)
	if out, err := processAvatarPhoto(nb.Bytes()); err != nil || len(out) > maxStoredPhotoBytes {
		t.Errorf("noisy photo: %d bytes, err %v; want at most %d", len(out), err, maxStoredPhotoBytes)
	}

	// Refusals, each with words the person can act on.
	gifHuge := []byte("GIF89a")
	gifHuge = binary.LittleEndian.AppendUint16(gifHuge, 20000)
	gifHuge = binary.LittleEndian.AppendUint16(gifHuge, 20000)
	gifHuge = append(gifHuge, 0, 0, 0, ';')
	for name, c := range map[string]struct {
		data []byte
		want errAvatarPhoto
	}{
		"text":            {[]byte("<html><script>alert(1)</script></html>"), errPhotoFormat},
		"svg":             {[]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), errPhotoFormat},
		"tiny":            {testPhoto(t, 20, 20), errPhotoSmall},
		"claims 20000 px": {gifHuge, errPhotoBig},
		"cut short":       {testPhoto(t, 300, 300)[:200], errPhotoFormat},
	} {
		if _, err := processAvatarPhoto(c.data); err != c.want {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}

// The file's name must end in an allowed extension that matches what the
// file really is.
func TestCheckPhotoName(t *testing.T) {
	pngData := testPhoto(t, 100, 100)
	for name, want := range map[string]error{
		"me.png":       nil,
		"ME.PNG":       nil,
		"me.jpg":       errPhotoName, // a PNG named as a JPEG
		"me.exe":       errPhotoName,
		"me.svg":       errPhotoName,
		"me.png.html":  errPhotoName,
		"me":           errPhotoName,
		"../../me.png": nil, // only the extension is read; the name is never used as a path
	} {
		if err := checkPhotoName(name, pngData); err != want {
			t.Errorf("%q: got %v, want %v", name, err, want)
		}
	}
	if err := checkPhotoName("me.png", []byte("not an image")); err != errPhotoFormat {
		t.Errorf("garbage named .png: got %v", err)
	}
}

// postPhoto sends the account page's upload form, as a browser would.
func (b *browser) postPhoto(path, csrf string, photo []byte) *httptest.ResponseRecorder {
	return b.postPhotoNamed(path, csrf, "me.png", photo)
}

func (b *browser) postPhotoNamed(path, csrf, filename string, photo []byte) *httptest.ResponseRecorder {
	b.e.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("csrf", csrf)
	if photo != nil {
		fw, err := mw.CreateFormFile("photo", filename)
		if err != nil {
			b.e.t.Fatal(err)
		}
		fw.Write(photo)
	}
	mw.Close()
	req := httptest.NewRequest("POST", testPublicURL+path, &body)
	req.RemoteAddr = b.ip + ":40000"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", testPublicURL)
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	b.e.h.ServeHTTP(rec, req)
	return rec
}

func TestAvatarPhoto(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	a, idA := e.signedInBrowser("ana@example.test", "192.0.2.90")
	mate, idMate := e.signedInBrowser("mo@example.test", "192.0.2.91")
	stranger, _ := e.signedInBrowser("sol@example.test", "192.0.2.92")
	// Mo joins Ana's team.
	if _, err := e.store.db.Exec(`UPDATE memberships SET team_id = (SELECT team_id FROM memberships WHERE account_id = ?), role = 'developer' WHERE account_id = ?`, idA, idMate); err != nil {
		t.Fatal(err)
	}

	// Without the form's CSRF field the upload is refused and nothing changes.
	if rec := a.postPhoto(avatarPhotoPath, "wrong", testPhoto(t, 300, 300)); rec.Code != http.StatusForbidden {
		t.Fatalf("upload without CSRF: %d, want 403", rec.Code)
	}
	// A file posted to any other form is refused too: only the upload path
	// reads multipart forms.
	if rec := a.postPhoto("/account/avatar", a.csrf("/account"), testPhoto(t, 300, 300)); rec.Code != http.StatusForbidden {
		t.Fatalf("multipart post to /account/avatar: %d, want 403", rec.Code)
	}
	// A photo whose name lies about it is refused.
	rec0 := a.postPhotoNamed(avatarPhotoPath, a.csrf("/account"), "me.exe", testPhoto(t, 300, 300))
	if rec0.Code != http.StatusBadRequest || !strings.Contains(rec0.Body.String(), "must end in .jpg") {
		t.Fatalf("upload named .exe: %d", rec0.Code)
	}
	// Not a photo: refused with a reason.
	rec := a.postPhoto(avatarPhotoPath, a.csrf("/account"), []byte("<html>hi</html>"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a photo the console can read") {
		t.Fatalf("upload of HTML: %d", rec.Code)
	}

	rec = a.postPhoto(avatarPhotoPath, a.csrf("/account"), testPhoto(t, 300, 300))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Your photo is saved") {
		t.Fatalf("upload: %d", rec.Code)
	}
	acct, err := e.store.AccountByID(idA)
	if err != nil {
		t.Fatal(err)
	}
	if acct.AvatarStyle != photoStyle || acct.AvatarPhoto == "" {
		t.Fatalf("after upload: style %q photo %q", acct.AvatarStyle, acct.AvatarPhoto)
	}
	url := avatarPhotoURL(idA, acct.AvatarPhoto)
	if !strings.Contains(rec.Body.String(), `<img class="av av-photo" src="`+url+`"`) {
		t.Error("the account page does not show the new photo")
	}

	// Ana and her teammate see it; a stranger gets the same 404 as for no
	// photo; a signed-out browser is sent to sign in.
	for who, b := range map[string]*browser{"owner": a, "teammate": mate} {
		rec := b.do("GET", url, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("%s GET photo: %d %q", who, rec.Code, rec.Header().Get("Content-Type"))
		}
		if !strings.HasPrefix(rec.Header().Get("Cache-Control"), "private") {
			t.Errorf("%s: photo Cache-Control %q, want private", who, rec.Header().Get("Cache-Control"))
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: photo lacks nosniff", who)
		}
		decodeJPEG(t, rec.Body.Bytes())
	}
	if rec := mate.do("GET", "/team", nil); rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), url) {
		t.Error("the team list does not show Ana's photo to her teammate")
	}
	if rec := stranger.do("GET", url, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("stranger GET photo: %d, want 404", rec.Code)
	}
	if rec := e.browser("192.0.2.93").do("GET", url, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("signed out GET photo: %d, want 303", rec.Code)
	}
	for _, bad := range []string{"/avatars/0.jpg", "/avatars/01.jpg", "/avatars/x.jpg", "/avatars/1.svg", "/avatars/1.png"} {
		if rec := a.do("GET", bad, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", bad, rec.Code)
		}
	}

	// Choosing a pattern keeps the photo for later; the photo style can be
	// chosen again only while a photo exists.
	form := map[string][]string{"csrf": {a.csrf("/account")}, "style": {"dots"}, "colour": {"teal"}}
	if rec := a.do("POST", "/account/avatar", form); rec.Code != http.StatusOK {
		t.Fatalf("choose dots: %d", rec.Code)
	}

	// Removing the photo deletes it, and the photo style is no longer taken.
	if rec := a.do("POST", "/account/avatar/photo/remove", map[string][]string{"csrf": {a.csrf("/account")}}); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d", rec.Code)
	}
	if rec := a.do("GET", url, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET removed photo: %d, want 404", rec.Code)
	}
	var n int
	e.store.db.QueryRow(`SELECT count(*) FROM avatar_photos WHERE account_id = ?`, idA).Scan(&n)
	if n != 0 {
		t.Fatal("the removed photo is still stored")
	}
	form = map[string][]string{"csrf": {a.csrf("/account")}, "style": {photoStyle}, "colour": {"teal"}}
	if rec := a.do("POST", "/account/avatar", form); rec.Code != http.StatusBadRequest {
		t.Fatalf("choosing the photo style with no photo: %d, want 400", rec.Code)
	}
}

// Each account may upload only so many photos an hour; the next attempt is
// refused with 429 and changes nothing. Another account is not affected.
func TestAvatarPhotoRateLimit(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	a, idA := e.signedInBrowser("ana@example.test", "192.0.2.94")
	b, _ := e.signedInBrowser("bo@example.test", "192.0.2.95")
	photo := testPhoto(t, 100, 100)
	for i := 0; i < photoUploadsPerHour; i++ {
		if rec := a.postPhoto(avatarPhotoPath, a.csrf("/account"), photo); rec.Code != http.StatusOK {
			t.Fatalf("upload %d: %d", i+1, rec.Code)
		}
	}
	before, _ := e.store.AccountByID(idA)
	if rec := a.postPhoto(avatarPhotoPath, a.csrf("/account"), testPhoto(t, 120, 120)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("upload past the limit: %d, want 429", rec.Code)
	}
	if after, _ := e.store.AccountByID(idA); after.AvatarPhoto != before.AvatarPhoto {
		t.Fatal("a refused upload changed the photo")
	}
	if rec := b.postPhoto(avatarPhotoPath, b.csrf("/account"), photo); rec.Code != http.StatusOK {
		t.Fatalf("another account's upload: %d", rec.Code)
	}
	// An hour later the limit has lifted.
	e.clock.Advance(time.Hour + time.Minute)
	if rec := a.postPhoto(avatarPhotoPath, a.csrf("/account"), photo); rec.Code != http.StatusOK {
		t.Fatalf("upload an hour later: %d", rec.Code)
	}
}
