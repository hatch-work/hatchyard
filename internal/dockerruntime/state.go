package dockerruntime

// The runner's own small state: the app range and each app's /27
// (subnets.State), and the administrator values of each shared database
// instance. It lives in a folder only the runner mounts (the
// hatchyard-runner volume, /state), one file per thing, each written
// whole through a rename, mode 0600.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/hatch-work/hatchyard/internal/shareddb"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

// FileState keeps the runner's state in Dir.
type FileState struct {
	Dir string
	mu  sync.Mutex
}

const subnetsFile = "subnets.json"

func (f *FileState) read(name string, v any) (bool, error) {
	b, err := os.ReadFile(filepath.Join(f.Dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("the runner's state file %s is damaged: %v", name, err)
	}
	return true, nil
}

func (f *FileState) write(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(f.Dir, "."+name+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(f.Dir, name))
}

// Load is subnets.Store's: the app range and the subnets handed out.
func (f *FileState) Load(context.Context) (subnets.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s subnets.State
	if _, err := f.read(subnetsFile, &s); err != nil {
		return s, err
	}
	if s.Subnets == nil {
		s.Subnets = map[string]string{}
	}
	return s, nil
}

// Save is subnets.Store's.
func (f *FileState) Save(_ context.Context, s subnets.State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.write(subnetsFile, s)
}

// SharedAdmin returns the administrator values of shared instance name,
// made once (a password of shareddb.PasswordLength letters and a 32-byte
// key) and kept, as the Kubernetes edition keeps them in a Secret.
func (f *FileState) SharedAdmin(_ context.Context, name string) (shareddb.Admin, error) {
	if _, ok := shareddb.ByName(name); !ok {
		return shareddb.Admin{}, fmt.Errorf("there is no shared instance %q", name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	file := "shared-" + name + ".json"
	var a shareddb.Admin
	ok, err := f.read(file, &a)
	if err != nil {
		return a, err
	}
	if ok {
		if a.Password == "" || a.Key == "" {
			return a, fmt.Errorf("the runner's state file %s lacks the shared %s's administrator values", file, name)
		}
		return a, nil
	}
	pw, err := randomLetters(shareddb.PasswordLength)
	if err != nil {
		return a, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return a, err
	}
	a = shareddb.Admin{Password: pw, Key: hex.EncodeToString(key)}
	return a, f.write(file, a)
}

const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// randomLetters is n letters and digits, evenly drawn.
func randomLetters(n int) (string, error) {
	out := make([]byte, 0, n)
	buf := make([]byte, 64)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			// 248 = 62*4: anything above is dropped so each letter is as likely.
			if b < 248 && len(out) < n {
				out = append(out, letters[int(b)%len(letters)])
			}
		}
	}
	return string(out), nil
}
