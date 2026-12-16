package state

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Identity struct {
	ActiveOrigin string `json:"active_origin,omitempty"`
	PanelURL     string `json:"panel_url"`
	NodeID       string `json:"node_id"`
	PrivateKey   []byte `json:"private_key"`
}
type Store struct {
	dir  string
	lock *os.File
}

func Open(dir string) (*Store, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = makePrivateDir(absolute); err != nil {
		return nil, err
	}
	if err = checkPrivateDir(absolute); err != nil {
		return nil, err
	}
	// Keep subsequent accesses tied to the resolved directory even if a
	// parent alias changes (notably /var on Darwin).
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	f, err := openPrivate(filepath.Join(absolute, "agent.lock"), true, 4096)
	if err != nil {
		return nil, fmt.Errorf("state directory already in use or lock unsafe: %w", err)
	}
	return &Store{absolute, f}, nil
}
func (s *Store) Close() error { return s.lock.Close() }
func validName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "." && !strings.ContainsAny(name, "/\\:")
}
func (s *Store) openRead(name string, limit int64) (*os.File, error) {
	if !validName(name) {
		return nil, fmt.Errorf("invalid state file name")
	}
	if err := checkPrivateDir(s.dir); err != nil {
		return nil, err
	}
	return openPrivate(filepath.Join(s.dir, name), false, limit)
}

// ReadServiceConfig validates the installer's private directory and config
// without competing with its installation lock while it starts the service.
func ReadServiceConfig(path string, v any) error {
	if !filepath.IsAbs(path) || filepath.Base(path) != "agent.json" {
		return errors.New("invalid service configuration path")
	}
	return (&Store{dir: filepath.Dir(path)}).Read("agent.json", v)
}

// ServiceNodeID is a read-only snapshot for native installer prompts and
// preflight. The service may hold the lock. Recheck under lock before writing.
func ServiceNodeID(dir, origin string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Base(dir) != "state" {
		return "", errors.New("invalid service state directory")
	}
	id, err := (&Store{dir: dir}).Identity(origin, false)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id.NodeID, nil
}

func (s *Store) Read(name string, v any) error {
	f, err := s.openRead(name, 4<<20)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 4*1024*1024+1))
	d.DisallowUnknownFields()
	if err = d.Decode(v); err != nil {
		return err
	}
	var rest any
	if d.Decode(&rest) != io.EOF {
		return fmt.Errorf("trailing state content")
	}
	return nil
}
func (s *Store) Write(name string, v any) error {
	if err := checkPrivateDir(s.dir); err != nil {
		return err
	}
	return WriteFile(s.dir, name, v)
}

// ReadUpdateFile is for the service launcher, which does not own the
// Agent state lock. The installer owns the directory. Apply the same file
// checks as the state store, while tolerating fields from newer supervisors.
func ReadUpdateFile(dir, name string, out any) error {
	if name != ".agent-update.json" && name != ".agent-update-history.json" {
		return errors.New("invalid update file name")
	}
	const limit = 1 << 20
	f, err := openPrivate(filepath.Join(dir, name), false, limit)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if len(b) > limit {
		return errors.New("update file too large")
	}
	return json.Unmarshal(b, out)
}

// WriteFile publishes JSON atomically in a caller-owned private directory.
func WriteFile(dirPath, name string, v any) error {
	if !validName(name) || name == "agent.lock" {
		return fmt.Errorf("invalid state file name")
	}

	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > 4*1024*1024 {
		return fmt.Errorf("state capacity exceeded")
	}
	f, err := createPrivateTemp(dirPath)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return publishFile(dirPath, f.Name(), filepath.Join(dirPath, name))
}
func (s *Store) Identity(origin string, create bool) (Identity, error) {
	var v Identity
	err := s.Read("identity.json", &v)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := s.CheckUnbound(false); err != nil {
			return v, err
		}
		_, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return v, e
		}
		v = Identity{PanelURL: origin, PrivateKey: key}
		return v, s.Write("identity.json", v)
	}
	if err != nil {
		return v, err
	}
	if v.PanelURL != origin || len(v.PrivateKey) != ed25519.PrivateKeySize {
		return v, fmt.Errorf("identity does not match Panel or has invalid key")
	}
	return v, nil
}

// Registered reports whether local enrollment has recorded a node ID.
func (s *Store) Registered(origin string) (bool, error) {
	id, err := s.Identity(origin, false)
	if err == nil {
		return id.NodeID != "", nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return false, s.CheckUnbound(false)
}

// CheckUnbound protects a directory with a missing identity from accidental
// reuse. Only explicit reenrollment can validate an unfinished key exchange.
func (s *Store) CheckUnbound(reenrolling bool) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("read state directory: %w", err)
	}
	for _, entry := range entries {
		if entry.Name() != "agent.lock" && !(reenrolling && entry.Name() == "reenrollment.json") {
			return errors.New("identity.json is missing from a state directory that contains existing data")
		}
	}
	return nil
}
