package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// DefaultSettingsFile is where the box keeps its backup settings (the
// bucket, its keys, the repository key and the stack id) between runs:
// a file only root can read, not a Secret in the cluster. A run puts them
// into a Secret in the backup namespace for as long as it lasts.
const DefaultSettingsFile = "/etc/hatchyard/backup-settings.json"

// Settings keeps the backup settings between runs.
type Settings interface {
	// Read is the settings, or nil (and no error) when there are none.
	Read() (map[string][]byte, error)
	Write(data map[string][]byte) error
}

// SettingsFile keeps the settings in a JSON file of mode 0600 in a
// directory of mode 0700. A file other users can read is refused.
type SettingsFile string

func (f SettingsFile) Read() (map[string][]byte, error) {
	st, err := os.Stat(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by other users (mode %o); it holds the backup keys, so make it private: chmod 600 %s", f, st.Mode().Perm(), f)
	}
	if st.Size() > 64<<10 {
		return nil, fmt.Errorf("%s is too big to be the backup settings", f)
	}
	b, err := os.ReadFile(string(f))
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s is damaged; run hatchyard backup setup again", f)
	}
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = []byte(v)
	}
	return out, nil
}

func (f SettingsFile) Write(data map[string][]byte) error {
	m := make(map[string]string, len(data))
	for k, v := range data {
		m[k] = string(v)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	dir := filepath.Dir(string(f))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".backup-settings-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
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
	return os.Rename(tmp.Name(), string(f))
}
