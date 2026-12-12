package setuprecord

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// chunkSize is how much plain text each sealed chunk holds, at most.
const chunkSize = 1 << 20

// recordInfo is the HKDF info that ties the derived key to this use.
const recordInfo = "hatchyard setup record v1"

// newAEAD is AES-256-GCM under a key derived from the recovery key and the
// record's own random salt, so no two records share a key and the chunk
// counter can be the nonce.
func newAEAD(key Key, salt []byte) (cipher.AEAD, error) {
	sub, err := hkdf.Key(sha256.New, key[:], salt, recordInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(sub)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// chunkNonce is chunk n's nonce: the counter, and a last flag, so a record
// cut after a whole chunk does not pass as complete.
func chunkNonce(n uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce, n)
	if last {
		nonce[11] = 1
	}
	return nonce
}

// sealWriter seals what is written to it in chunks: each chunk is its
// sealed length (4 bytes, big-endian) and the sealed bytes. Close seals the
// last chunk, which may be empty. aad, the record's header line, is the
// additional data of every chunk.
type sealWriter struct {
	aead cipher.AEAD
	w    io.Writer
	aad  []byte
	buf  []byte
	n    uint64
}

func (s *sealWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		room := chunkSize - len(s.buf)
		if room > len(p) {
			room = len(p)
		}
		s.buf = append(s.buf, p[:room]...)
		p = p[room:]
		// A full chunk is sealed only once more follows, so the last
		// chunk is always the one Close seals.
		if len(s.buf) == chunkSize && len(p) > 0 {
			if err := s.flush(false); err != nil {
				return 0, err
			}
		}
	}
	return total, nil
}

func (s *sealWriter) flush(last bool) error {
	sealed := s.aead.Seal(nil, chunkNonce(s.n, last), s.buf, s.aad)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(sealed)))
	if _, err := s.w.Write(l[:]); err != nil {
		return err
	}
	if _, err := s.w.Write(sealed); err != nil {
		return err
	}
	s.n++
	s.buf = s.buf[:0]
	return nil
}

func (s *sealWriter) Close() error { return s.flush(true) }

// errChunk is any chunk that does not open, a missing last chunk, or
// anything after it.
var errChunk = errors.New("a sealed chunk does not open")

// openReader opens what a sealWriter wrote. It returns io.EOF only after
// the last chunk opened and nothing follows it.
type openReader struct {
	aead cipher.AEAD
	r    io.Reader
	aad  []byte
	buf  []byte
	n    uint64
	done bool
}

func (o *openReader) Read(p []byte) (int, error) {
	for len(o.buf) == 0 {
		if o.done {
			return 0, io.EOF
		}
		if err := o.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, o.buf)
	o.buf = o.buf[n:]
	return n, nil
}

func (o *openReader) next() error {
	var l [4]byte
	if _, err := io.ReadFull(o.r, l[:]); err != nil {
		return errChunk // cut before the last chunk
	}
	size := binary.BigEndian.Uint32(l[:])
	if size < uint32(o.aead.Overhead()) || size > chunkSize+uint32(o.aead.Overhead()) {
		return errChunk
	}
	sealed := make([]byte, size)
	if _, err := io.ReadFull(o.r, sealed); err != nil {
		return errChunk
	}
	plain, err := o.aead.Open(nil, chunkNonce(o.n, false), sealed, o.aad)
	if err != nil {
		plain, err = o.aead.Open(nil, chunkNonce(o.n, true), sealed, o.aad)
		if err != nil {
			return errChunk
		}
		// The last chunk: nothing may follow it.
		var one [1]byte
		if _, err := io.ReadFull(o.r, one[:]); err == nil {
			return errChunk
		}
		o.done = true
	}
	o.n++
	o.buf = plain
	return nil
}
