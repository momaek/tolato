package identity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// Identity holds the persistent agent identity assigned by the server.
type Identity struct {
	NodeID string `json:"node_id"`
	Secret string `json:"secret"`
	// PreviousSecret is the secret that Secret is replacing. It is kept from the
	// moment a rotation is saved until the server has accepted the new secret,
	// so that whichever way the rotation ends the agent holds a valid one.
	PreviousSecret string `json:"previous_secret,omitempty"`

	Hostname string `json:"hostname"`
	Region   string `json:"region,omitempty"`
	OS       string `json:"os"`
	Version  string `json:"version"`
}

// Store manages reading and writing identity to disk.
type Store struct {
	path string // full path to identity.json
}

// NewStore creates a Store that persists identity at dataDir/identity.json.
func NewStore(dataDir string) *Store {
	return &Store{
		path: filepath.Join(dataDir, "identity.json"),
	}
}

// Load reads the identity file. Returns nil if the file does not exist.
func (s *Store) Load() (*Identity, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var id Identity
	if err := json.Unmarshal(data, &id); err != nil {
		return nil, err
	}
	return &id, nil
}

// Save atomically replaces the identity file (mode 0600), creating the directory
// if needed. It returns nil only once the new content would survive a power
// loss; on error the file holds either the old identity or the new one, whole.
func (s *Store) Save(id *Identity) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir makes a rename in dir durable. Windows can't sync a directory, and
// some filesystems refuse to; there the rename is as durable as it gets.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

// Path returns the identity file path (for logging).
func (s *Store) Path() string {
	return s.path
}
