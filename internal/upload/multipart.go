package upload

// The console's upload: a multipart/form-data body, streamed. Its parts,
// in order:
//
//  1. optional text parts (PartRequestedBy, and PartInputPrefix+<key> for
//     an install), as the caller takes them;
//  2. per file, a part named PartPath (the file's relative path, with /
//     between folders) followed at once by a part named PartFile (its
//     bytes).
//
// Anything else is refused: a file without a path before it, a path
// without its file, a text part after the first file, an unknown part.
// Go's Part.FileName drops folders, so the path comes in its own part.
//
// The caps are checked as the body is read: the file past MaxFiles is
// refused at its path, a file over MaxFileBytes once MaxFileBytes+1 of
// its bytes are read, the total as soon as a file takes it over. Nothing
// is written to disk (multipart.Reader.NextPart, never
// ParseMultipartForm).

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
)

// MultipartType is the media type of an upload's body.
const MultipartType = "multipart/form-data"

// Form is a read multipart upload: its text parts and its files.
type Form struct {
	Fields map[string]string
	*Set
}

// Boundary checks that contentType is multipart/form-data with a boundary
// and returns the boundary.
func Boundary(contentType string) (string, error) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt != MultipartType || params["boundary"] == "" {
		return "", errors.New("the upload must be sent as " + MultipartType + " with a boundary")
	}
	return params["boundary"], nil
}

// errTooLarge is the refusal of a body over its cap.
var errTooLarge = fmt.Errorf("the upload is larger than %s, more than one upload may hold", mb(MaxBody))

// TooLarge reports whether err refused an upload whose body was over
// MaxBody.
func TooLarge(err error) bool { return errors.Is(err, errTooLarge) }

// errTooLong is a text part over its cap.
var errTooLong = errors.New("too long")

// readErr is the refusal of a body that could not be read: over the cap
// http.MaxBytesReader sets, or broken.
func readErr(err error) error {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return errTooLarge
	}
	return errors.New("the upload could not be read: it is not a whole " + MultipartType + " body")
}

// ReadMultipart reads an upload from body, whose Content-Type is
// contentType. field reports whether a text part of that name is taken.
// A common top folder is stripped from the paths.
func ReadMultipart(body io.Reader, contentType string, field func(name string) bool) (*Form, error) {
	boundary, err := Boundary(contentType)
	if err != nil {
		return nil, err
	}
	r := &partReader{mr: multipart.NewReader(body, boundary), b: newBuilder(), fields: map[string]string{}, field: field}
	for {
		part, err := r.mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, readErr(err)
		}
		// On a refusal the part is left as it is: closing it would read
		// the rest of it.
		if err := r.take(part); err != nil {
			return nil, err
		}
	}
	if r.havePath {
		return nil, fmt.Errorf("%s: the %s part has no %s part after it", Show(r.path), PartPath, PartFile)
	}
	set, err := r.b.finish(true)
	if err != nil {
		return nil, err
	}
	return &Form{Fields: r.fields, Set: set}, nil
}

// partReader is the state of one ReadMultipart.
type partReader struct {
	mr     *multipart.Reader
	b      *builder
	fields map[string]string
	field  func(string) bool
	// path is the last path part's path; havePath says its file part is
	// still to come; files says a file has begun.
	path            string
	havePath, files bool
}

// take reads one part.
func (r *partReader) take(part *multipart.Part) error {
	name := part.FormName()
	switch {
	case name == PartPath:
		if r.havePath {
			return fmt.Errorf("%s: a %s part must be followed by its %s part", Show(r.path), PartPath, PartFile)
		}
		p, err := readSmall(part, MaxPathPart)
		if errors.Is(err, errTooLong) {
			return fmt.Errorf("a %s part is longer than %d bytes", PartPath, MaxPathPart)
		}
		if err != nil {
			return err
		}
		r.path, r.havePath, r.files = p, true, true
		return nil
	case name == PartFile:
		if !r.havePath {
			return fmt.Errorf("a %s part came without a %s part before it", PartFile, PartPath)
		}
		r.havePath = false
		return readFile(r.b, r.path, part)
	case r.files:
		return fmt.Errorf("the part %s came after the first file; text parts go before the files", Show(name))
	case r.field == nil || !r.field(name):
		return fmt.Errorf("the upload has a part named %s, which it does not take", Show(name))
	case len(r.fields) >= MaxFields:
		return fmt.Errorf("the upload has more than %d text parts", MaxFields)
	}
	if _, dup := r.fields[name]; dup {
		return fmt.Errorf("the part %s is in the upload twice", Show(name))
	}
	v, err := readSmall(part, MaxFieldBytes)
	if errors.Is(err, errTooLong) {
		return fmt.Errorf("the part %s is longer than %d bytes", Show(name), MaxFieldBytes)
	}
	if err != nil {
		return err
	}
	r.fields[name] = v
	return nil
}

// readSmall reads a text part of at most max bytes, as it is: a path that
// is not valid text is refused by CheckPath.
func readSmall(r io.Reader, max int) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return "", readErr(err)
	}
	if len(data) > max {
		return "", errTooLong
	}
	return string(data), nil
}

// readFile reads one file part into b, never more than MaxFileBytes+1
// bytes of it.
func readFile(b *builder, p string, r io.Reader) error {
	ignored, err := b.begin(p)
	if err != nil {
		return err
	}
	if ignored {
		// Dropped: read past it, bounded by the body's own cap.
		if _, err := io.Copy(io.Discard, r); err != nil {
			return readErr(err)
		}
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxFileBytes+1))
	if err != nil {
		return readErr(err)
	}
	if len(data) > MaxFileBytes {
		return tooBig(p)
	}
	return b.add(p, data)
}
