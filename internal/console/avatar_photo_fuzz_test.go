package console

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"path"
	"runtime"
	"strings"
	"testing"
)

// photoSeeds adds small valid images of every accepted format, the EXIF
// JPEGs the unit tests use, and a few headers that claim huge sizes.
func photoSeeds(f *testing.F) [][]byte {
	img := image.NewRGBA(image.Rect(0, 0, 80, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 80; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 200, 255})
		}
	}
	var p, j, g bytes.Buffer
	if err := png.Encode(&p, img); err != nil {
		f.Fatal(err)
	}
	if err := jpeg.Encode(&j, img, &jpeg.Options{Quality: 50}); err != nil {
		f.Fatal(err)
	}
	if err := gif.Encode(&g, img, &gif.Options{NumColors: 16}); err != nil {
		f.Fatal(err)
	}
	seeds := [][]byte{p.Bytes(), j.Bytes(), g.Bytes()}
	for _, o := range []int{1, 3, 6, 8} {
		seeds = append(seeds, jpegWithExifF(f, 70, 64, o))
	}
	// A PNG header that claims 100000 x 100000.
	big := append([]byte{}, p.Bytes()...)
	binary.BigEndian.PutUint32(big[16:], 100000)
	binary.BigEndian.PutUint32(big[20:], 100000)
	seeds = append(seeds, big)
	// A tiny WebP (lossless, 1 x 1) and a VP8X header claiming 64 x 64.
	seeds = append(seeds,
		[]byte("RIFF\x1a\x00\x00\x00WEBPVP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x10\x07\x10\x11\x11\x88\x88\xfe\x07\x00"),
		[]byte("RIFF\x30\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x3f\x00\x00\x3f\x00\x00VP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x10\x07\x10\x11\x11\x88\x88\xfe\x07\x00"),
	)
	return seeds
}

// jpegWithExifF is jpegWithExif for a fuzz seed.
func jpegWithExifF(f *testing.F, w, h, o int) []byte {
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, src, &jpeg.Options{Quality: 50}); err != nil {
		f.Fatal(err)
	}
	tiff := []byte("II*\x00\x08\x00\x00\x00")
	tiff = binary.LittleEndian.AppendUint16(tiff, 1)
	tiff = binary.LittleEndian.AppendUint16(tiff, 0x0112)
	tiff = binary.LittleEndian.AppendUint16(tiff, 3)
	tiff = binary.LittleEndian.AppendUint32(tiff, 1)
	tiff = binary.LittleEndian.AppendUint16(tiff, uint16(o))
	tiff = append(tiff, 0, 0, 0, 0, 0, 0)
	seg := append([]byte("Exif\x00\x00"), tiff...)
	app1 := binary.BigEndian.AppendUint16([]byte{0xFF, 0xE1}, uint16(len(seg)+2))
	app1 = append(app1, seg...)
	d := plain.Bytes()
	out := append([]byte{}, d[:2]...)
	out = append(out, app1...)
	return append(out, d[2:]...)
}

// FuzzProcessAvatarPhoto: any upload either fails with an errAvatarPhoto
// (anything else makes the upload handler panic) or yields a 256 x 256 JPEG
// of at most maxStoredPhotoBytes. The memory it takes is bounded by the size
// the header claims, which must itself be within the limits.
func FuzzProcessAvatarPhoto(f *testing.F) {
	for _, s := range photoSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxAvatarUploadBytes {
			return
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, err := processAvatarPhoto(data)
		runtime.ReadMemStats(&after)
		cfg, _, cerr := image.DecodeConfig(bytes.NewReader(data))
		// Decoding, turning and scaling take a few copies of the pixels;
		// 32 bytes a claimed pixel plus 16 MB is far above that, and far
		// below what an unchecked size would take.
		limit := uint64(16 << 20)
		if cerr == nil && cfg.Width <= maxAvatarSide && cfg.Height <= maxAvatarSide {
			limit += 32 * uint64(cfg.Width) * uint64(cfg.Height)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > limit {
			t.Fatalf("allocated %d bytes for a %d-byte file claiming %dx%d (limit %d)", used, len(data), cfg.Width, cfg.Height, limit)
		}
		if err != nil {
			var msg errAvatarPhoto
			if !errors.As(err, &msg) {
				t.Fatalf("error %v (%T) is not an errAvatarPhoto", err, err)
			}
			if out != nil {
				t.Fatal("error with output")
			}
			return
		}
		if cerr != nil || cfg.Width > maxAvatarSide || cfg.Height > maxAvatarSide ||
			cfg.Width*cfg.Height > maxAvatarPixels || cfg.Width < 64 || cfg.Height < 64 {
			t.Fatalf("accepted a photo claiming %dx%d (%v)", cfg.Width, cfg.Height, cerr)
		}
		if len(out) > maxStoredPhotoBytes {
			t.Fatalf("stored photo is %d bytes", len(out))
		}
		img, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("output is not a JPEG: %v", err)
		}
		if b := img.Bounds(); b.Dx() != avatarPhotoSide || b.Dy() != avatarPhotoSide {
			t.Fatalf("output is %v", b)
		}
	})
}

// FuzzCheckPhotoName: a name is accepted only when it ends in an allowed
// extension that matches the content's real format; errors are always the
// person-facing errAvatarPhoto.
func FuzzCheckPhotoName(f *testing.F) {
	seeds := photoSeeds(f)
	for i, name := range []string{"me.png", "me.jpg", "me.gif", "me.JPEG", "me.webp", "me.webp", "x.png.html", "", ".png", "a/b.png"} {
		f.Add(name, seeds[i%len(seeds)])
	}
	f.Fuzz(func(t *testing.T, name string, data []byte) {
		err := checkPhotoName(name, data)
		if err != nil {
			var msg errAvatarPhoto
			if !errors.As(err, &msg) {
				t.Fatalf("error %v (%T) is not an errAvatarPhoto", err, err)
			}
			return
		}
		want, ok := photoExtensions[strings.ToLower(path.Ext(name))]
		if !ok {
			t.Fatalf("accepted name %q", name)
		}
		_, format, cerr := image.DecodeConfig(bytes.NewReader(data))
		if cerr != nil || format != want {
			t.Fatalf("accepted %q for a %q file (%v)", name, format, cerr)
		}
	})
}

// FuzzJPEGOrientation: jpegOrientation and tiffOrientation never panic and
// always return an orientation from 1 to 8.
func FuzzJPEGOrientation(f *testing.F) {
	for _, s := range photoSeeds(f) {
		f.Add(s)
	}
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x10Exif\x00\x00MM\x00*\xff\xff\xff\xff"))
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x02"))
	f.Fuzz(func(t *testing.T, d []byte) {
		if o := jpegOrientation(d); o < 1 || o > 8 {
			t.Fatalf("jpegOrientation = %d", o)
		}
		if o := tiffOrientation(d); o < 1 || o > 8 {
			t.Fatalf("tiffOrientation = %d", o)
		}
	})
}
