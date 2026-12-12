// Package setuprecord is the setup record a Hatchyard server keeps on its
// data disk (docs/specs/2026-12-11-hatchyard-keep-disk.md): everything a
// new server needs, with that disk attached, to come back as the server
// that wrote it. It holds the install's settings and keys, k3s's token,
// certificates and datastore, and the host files k3s needs.
//
// The record is one file. Its first line is a header in plain JSON that
// holds no secret: the format, who wrote it and when, the domain, whether
// the server was parked, the recovery key's id and a salt. The rest is a
// gzip'd tar, sealed with AES-256-GCM in chunks under a key derived from
// the recovery key; the header line is the additional data of every chunk.
// The recovery key is never on the disk, so the disk alone does not open
// the record.
package setuprecord

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Format is the record format this Hatchyard writes and reads.
const Format = 1

// recordTag is the header's "record" field.
const recordTag = "hatchyard setup"

// Header is the record's first line, in plain text.
type Header struct {
	Record string `json:"record"`
	Format int    `json:"format"`
	// WrittenBy is the Hatchyard version that wrote it.
	WrittenBy string    `json:"written_by"`
	WrittenAt time.Time `json:"written_at"`
	// Domain is the server's domain; IPMode a server with none.
	Domain string `json:"domain,omitempty"`
	IPMode bool   `json:"ip_mode,omitempty"`
	// Parked: written by hatchyard park, with every app and k3s stopped.
	Parked bool `json:"parked,omitempty"`
	// KeyID is the recovery key's id (Key.ID).
	KeyID string `json:"key_id"`
	// Salt makes this record's sealing key its own.
	Salt []byte `json:"salt"`
}

// Block is an installed building block.
type Block struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Revision int    `json:"revision"`
}

// Volume is a claim and the folder of its volume under k3s's storage.
type Volume struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Folder    string `json:"folder"`
	Size      string `json:"size,omitempty"`
}

// Manifest is what the record says about the server, beside its files.
type Manifest struct {
	// NodeName is the k3s node's name; local-path volumes are pinned to it.
	NodeName   string `json:"node_name"`
	K3sVersion string `json:"k3s_version,omitempty"`
	// Agent: the installer agent ran as a systemd service.
	Agent   bool     `json:"agent,omitempty"`
	Blocks  []Block  `json:"blocks,omitempty"`
	Volumes []Volume `json:"volumes,omitempty"`
}

// Entry is one file of the record: Name is a plain file name for the
// config folder, an absolute path for a host file.
type Entry struct {
	Name string
	Mode fs.FileMode
	Data []byte
}

// Contents is what Write puts in a record.
type Contents struct {
	Manifest Manifest
	// Config are the files of the config folder (/etc/hatchyard).
	Config []Entry
	// Host are other files of the machine, by absolute path.
	Host []Entry
	// Datastore is the path of a copy of k3s's datastore to put in the
	// record; "" puts none.
	Datastore string
}

// Opened is a record that opened.
type Opened struct {
	Header   Header
	Manifest Manifest
	Config   []Entry
	Host     []Entry
	// Datastore: the record held k3s's datastore (written where Open
	// was asked to put it).
	Datastore bool
}

var (
	// ErrNoRecord is a disk with no setup record.
	ErrNoRecord = errors.New("there is no setup record on the disk")
	// ErrWrongKey is a recovery key that is not the record's.
	ErrWrongKey = errors.New("this recovery key is not the one of this disk's setup record")
	// ErrDamaged is a record that does not open with its own key, or
	// is not whole.
	ErrDamaged = errors.New("the setup record on the disk is damaged or incomplete")
	// ErrNewerFormat is a record written by a newer Hatchyard.
	ErrNewerFormat = errors.New("the setup record was written by a newer Hatchyard")
)

const (
	maxHeaderLine = 64 << 10
	// maxEntry and maxEntries bound the files held in memory.
	maxEntry   = 4 << 20
	maxEntries = 64 << 20
	// Names of the payload's entries.
	manifestName  = "manifest.json"
	configPrefix  = "config/"
	hostPrefix    = "host/"
	datastoreName = "k3s/state.db"
)

// Check refuses a header this Hatchyard cannot read.
func (h Header) Check() error {
	if h.Format > Format {
		by := h.WrittenBy
		if by == "" {
			by = "a newer version"
		}
		return fmt.Errorf("%w (%s, record format %d; this one reads format %d). Use Hatchyard %s or newer", ErrNewerFormat, by, h.Format, Format, by)
	}
	if h.Format < 1 {
		return ErrDamaged
	}
	return nil
}

func checkConfigName(n string) error {
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, `/\`) {
		return fmt.Errorf("%q is not a plain file name", n)
	}
	return nil
}

func checkHostName(n string) error {
	if !strings.HasPrefix(n, "/") || path.Clean(n) != n || n == "/" {
		return fmt.Errorf("%q is not a clean absolute path", n)
	}
	return nil
}

// Write writes the record at p, replacing the one there only once the new
// one is whole: a temporary file in the same folder, synced, then renamed.
// h's format, key id and salt are set here.
func Write(p string, key Key, h Header, c Contents) error {
	for _, e := range c.Config {
		if err := checkConfigName(e.Name); err != nil {
			return fmt.Errorf("config file: %v", err)
		}
	}
	for _, e := range c.Host {
		if err := checkHostName(e.Name); err != nil {
			return fmt.Errorf("host file: %v", err)
		}
	}
	h.Record, h.Format, h.KeyID = recordTag, Format, key.ID()
	h.Salt = make([]byte, 16)
	if _, err := rand.Read(h.Salt); err != nil {
		return errors.New("this machine's random source failed")
	}
	line, err := json.Marshal(h)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	aead, err := newAEAD(key, h.Salt)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("could not make %s: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".record-*.tmp")
	if err != nil {
		return fmt.Errorf("could not write the setup record in %s: %v", dir, err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		tmp.Close()
		return err
	}
	bw := bufio.NewWriterSize(tmp, 256<<10)
	err = func() error {
		if _, err := bw.Write(line); err != nil {
			return err
		}
		sw := &sealWriter{aead: aead, w: bw, aad: line}
		gz := gzip.NewWriter(sw)
		tw := tar.NewWriter(gz)
		m, err := json.Marshal(c.Manifest)
		if err != nil {
			return err
		}
		if err := addBytes(tw, manifestName, 0o600, m); err != nil {
			return err
		}
		for _, e := range c.Config {
			if err := addBytes(tw, configPrefix+e.Name, e.Mode, e.Data); err != nil {
				return err
			}
		}
		for _, e := range c.Host {
			if err := addBytes(tw, hostPrefix+strings.TrimPrefix(e.Name, "/"), e.Mode, e.Data); err != nil {
				return err
			}
		}
		if c.Datastore != "" {
			if err := addFile(tw, datastoreName, c.Datastore); err != nil {
				return err
			}
		}
		if err := tw.Close(); err != nil {
			return err
		}
		if err := gz.Close(); err != nil {
			return err
		}
		if err := sw.Close(); err != nil {
			return err
		}
		return bw.Flush()
	}()
	if err != nil {
		tmp.Close()
		return fmt.Errorf("could not write the setup record: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("could not write the setup record: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("could not write the setup record: %v", err)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return fmt.Errorf("could not save the setup record: %v", err)
	}
	syncDir(dir)
	return nil
}

// syncDir makes a rename in dir last through a power cut. Where folders
// cannot be synced (Windows), it does nothing.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

func addBytes(tw *tar.Writer, name string, mode fs.FileMode, data []byte) error {
	if mode == 0 {
		mode = 0o600
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: int64(mode.Perm()), Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func addFile(tw *tar.Writer, name, src string) error {
	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("could not read the datastore copy: %v", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// readHeaderLine reads and parses the record's first line.
func readHeaderLine(br *bufio.Reader) (Header, []byte, error) {
	var h Header
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) || len(line) > maxHeaderLine {
			return h, nil, ErrDamaged
		}
	}
	if err := json.Unmarshal(line, &h); err != nil || h.Record != recordTag {
		return h, nil, ErrDamaged
	}
	return h, line, nil
}

// ReadHeader reads the record's plain header, without a key.
func ReadHeader(p string) (Header, error) {
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return Header{}, ErrNoRecord
	}
	if err != nil {
		return Header{}, fmt.Errorf("could not read the setup record: %v", err)
	}
	defer f.Close()
	h, _, err := readHeaderLine(bufio.NewReader(f))
	return h, err
}

// Open opens the record at p with key. The datastore, when the record
// holds one, is written to datastoreTo (through a temporary file next to
// it, renamed only once the whole record opened); "" leaves it out. A key
// that is not the record's is ErrWrongKey; a record that does not open, or
// is not whole, is ErrDamaged, and then nothing is written.
func Open(p string, key Key, datastoreTo string) (*Opened, error) {
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoRecord
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the setup record: %v", err)
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 256<<10)
	h, line, err := readHeaderLine(br)
	if err != nil {
		return nil, err
	}
	if err := h.Check(); err != nil {
		return nil, err
	}
	if h.KeyID != key.ID() {
		return nil, ErrWrongKey
	}
	aead, err := newAEAD(key, h.Salt)
	if err != nil {
		return nil, err
	}
	o := &Opened{Header: h}
	var tmpDB string
	defer func() {
		if tmpDB != "" {
			os.Remove(tmpDB)
		}
	}()
	err = func() error {
		or := &openReader{aead: aead, r: br, aad: line}
		gz, err := gzip.NewReader(or)
		if err != nil {
			return err
		}
		tr := tar.NewReader(gz)
		held := 0
		seenManifest := false
		for {
			th, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if th.Typeflag != tar.TypeReg {
				return fmt.Errorf("entry %q is not a file", th.Name)
			}
			if th.Name == datastoreName {
				if datastoreTo == "" {
					if _, err := io.Copy(io.Discard, tr); err != nil {
						return err
					}
				} else if tmpDB, err = writeTemp(datastoreTo, tr); err != nil {
					return err
				}
				o.Datastore = true
				continue
			}
			if th.Size > maxEntry || held+int(th.Size) > maxEntries {
				return fmt.Errorf("entry %q is too big", th.Name)
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxEntry+1))
			if err != nil {
				return err
			}
			held += len(data)
			mode := fs.FileMode(th.Mode).Perm()
			switch {
			case th.Name == manifestName:
				if err := json.Unmarshal(data, &o.Manifest); err != nil {
					return err
				}
				seenManifest = true
			case strings.HasPrefix(th.Name, configPrefix):
				n := strings.TrimPrefix(th.Name, configPrefix)
				if err := checkConfigName(n); err != nil {
					return err
				}
				o.Config = append(o.Config, Entry{Name: n, Mode: mode, Data: data})
			case strings.HasPrefix(th.Name, hostPrefix):
				n := "/" + strings.TrimPrefix(th.Name, hostPrefix)
				if err := checkHostName(n); err != nil {
					return err
				}
				o.Host = append(o.Host, Entry{Name: n, Mode: mode, Data: data})
			default:
				return fmt.Errorf("unknown entry %q", th.Name)
			}
		}
		if !seenManifest {
			return errors.New("no manifest")
		}
		// The tar's end is not the record's: the gzip stream and the
		// sealed stream must end too, at their last chunk.
		if _, err := io.Copy(io.Discard, gz); err != nil {
			return err
		}
		if err := gz.Close(); err != nil {
			return err
		}
		var one [1]byte
		if n, err := or.Read(one[:]); n != 0 || !errors.Is(err, io.EOF) {
			return errors.New("data after the end")
		}
		return nil
	}()
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", ErrDamaged, err)
	}
	if tmpDB != "" {
		if err := os.Rename(tmpDB, datastoreTo); err != nil {
			return nil, fmt.Errorf("could not put k3s's datastore at %s: %v", datastoreTo, err)
		}
		tmpDB = ""
	}
	return o, nil
}

// writeTemp copies r into a new temporary file next to dst (0600), synced,
// and returns its path.
func writeTemp(dst string, r io.Reader) (string, error) {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".restore-*.tmp")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	_ = os.Chmod(name, 0o600)
	return name, nil
}
