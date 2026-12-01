package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"

	"cubby/internal/db"
)

// savedConnection is one connection as stored on disk. The password is in the OS
// keychain when Keychain is set. Otherwise it is plaintext here, as in ~/.pgpass, so the
// file must stay readable by its owner only.
type savedConnection struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	Port     string `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Keychain bool   `json:"keychain,omitempty"`
	Database string `json:"database"`
	Options  string `json:"options"`
	SSH      string `json:"ssh"`
	ReadOnly bool   `json:"read_only"`
}

// keychainService is the service of every keychain item that cubby saves.
const keychainService = "cubby"

// legacyName is cubby's old name. Its config directory and keychain items move over.
const legacyName = "dbtui"

// secretKey is the keychain account that holds connection c's password. It is made of
// the settings that pick the server and the user, so an item that the file no longer
// matches can never send its password to another server.
func secretKey(c db.Connection) string {
	key, _ := json.Marshal([]string{c.Name, c.Kind, c.Host, c.Port, c.User, c.Database})
	return string(key)
}

// connectionsPath returns ~/.config/cubby/connections.json. os.UserConfigDir is not used
// because on macOS it points to ~/Library/Application Support.
func connectionsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "cubby", "connections.json"), nil
}

// moveLegacyDir moves the config directory of legacyName, beside the one that holds
// path, into its place. It does nothing when that directory exists already, or when
// there is nothing to move.
func moveLegacyDir(path string) error {
	dir := filepath.Dir(path)
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err := os.Rename(filepath.Join(filepath.Dir(dir), legacyName), dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// loadConnections reads the saved connections, with their passwords from the keychain.
// A missing file means none are saved. It also returns the passwords that it read from
// the keychain, by secretKey. A keychain item that is gone leaves its password empty.
func loadConnections(path string) ([]db.Connection, map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var saved []savedConnection
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	conns := make([]db.Connection, len(saved))
	held := map[string]string{}
	for i, s := range saved {
		conns[i] = db.Connection{
			Name: s.Name, Kind: s.Kind, Host: s.Host, Port: s.Port,
			User: s.User, Password: s.Password, Database: s.Database, Options: s.Options, SSH: s.SSH, ReadOnly: s.ReadOnly,
		}
		if !s.Keychain {
			continue
		}
		key := secretKey(conns[i])
		password, err := keyring.Get(keychainService, key)
		if errors.Is(err, keyring.ErrNotFound) {
			// An item saved under the old name is used, but is not held, so
			// restoreConns moves it.
			if password, err := keyring.Get(legacyName, key); err == nil {
				conns[i].Password = password
			}
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("keychain: %w", err)
		}
		conns[i].Password, held[key] = password, password
	}
	return conns, held, nil
}

// keychainError reports that the file was saved with its passwords in it, because the
// keychain could not take them.
type keychainError struct{ err error }

func (e keychainError) Error() string {
	return "passwords kept in the file: keychain: " + e.err.Error()
}

// saveConnections writes the connections to path and their passwords to the keychain.
// held is what the keychain holds, by secretKey, and it returns what the keychain holds
// afterwards. An item is removed only once the file no longer needs it, so a failed
// write leaves the old file working. If the keychain fails, the passwords go into the
// file, and the error is a keychainError.
func saveConnections(path string, conns []db.Connection, held map[string]string) (map[string]string, error) {
	saved := make([]savedConnection, len(conns))
	want := map[string]string{}
	for i, c := range conns {
		saved[i] = savedConnection{
			Name: c.Name, Kind: c.Kind, Host: c.Host, Port: c.Port,
			User: c.User, Password: c.Password, Database: c.Database, Options: c.Options, SSH: c.SSH, ReadOnly: c.ReadOnly,
		}
		if c.Password == "" {
			continue
		}
		// Two connections with the same key but different passwords cannot share an
		// item, so the later one keeps its password in the file.
		key := secretKey(c)
		if p, ok := want[key]; ok && p != c.Password {
			continue
		}
		want[key] = c.Password
		saved[i].Password, saved[i].Keychain = "", true
	}
	now := map[string]string{}
	for key, password := range held {
		now[key] = password
	}
	var kerr error
	for key, password := range want {
		if p, ok := held[key]; ok && p == password {
			continue
		}
		if kerr = keyring.Set(keychainService, key, password); kerr != nil {
			break
		}
		now[key] = password
	}
	if kerr != nil {
		for i, c := range conns {
			saved[i].Password, saved[i].Keychain = c.Password, false
		}
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return now, err
	}
	if err := writeFileAtomic(path, append(data, '\n')); err != nil {
		return now, err
	}
	if kerr != nil {
		return now, keychainError{kerr}
	}
	for key := range now {
		if _, ok := want[key]; ok {
			continue
		}
		if err := keyring.Delete(keychainService, key); err == nil || errors.Is(err, keyring.ErrNotFound) {
			delete(now, key)
		}
	}
	return now, nil
}

// writeFileAtomic replaces the file at path with data in one step. The temporary file
// is created with mode 0600, and the rename keeps that mode.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// Without this, a power cut after the rename could leave an empty file.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// persistConns writes the connection list, if this model has a file for it. It
// returns a note for the flash when that fails: the connections stay usable until quit.
func (m *model) persistConns() string {
	if m.connsPath == "" {
		return ""
	}
	held, err := saveConnections(m.connsPath, m.conns, m.secrets)
	m.secrets = held
	var kerr keychainError
	if errors.As(err, &kerr) {
		return " (" + oneLine(err) + ")"
	}
	if err != nil {
		return " (not saved: " + oneLine(err) + ")"
	}
	return ""
}

// restoreConns loads the saved connections into the model. If the file cannot be read,
// the model stops saving, so that it does not overwrite connections it could not load.
func (m *model) restoreConns(path string) {
	conns, held, err := loadConnections(path)
	if err != nil {
		m.flash, m.failed = "Connections will not be saved: "+oneLine(err), true
		return
	}
	m.connsPath, m.conns, m.secrets = path, conns, held
	// Without its history, completion still works: it only stops remembering joins.
	if joins, err := loadJoins(joinsPathBeside(path)); err == nil {
		m.joins, m.joinsPath = joins, joinsPathBeside(path)
	}
	if len(conns) == 0 {
		return
	}
	m.flash = "Loaded saved connections: press enter to connect"
	// A password that is not in the keychain yet, as in a file from before it was
	// used, or one saved under the old name, moves there now.
	for _, c := range conns {
		if _, ok := held[secretKey(c)]; c.Password != "" && !ok {
			if note := m.persistConns(); note != "" {
				m.flash, m.failed = m.flash+note, true
				return
			}
			m.flash = "Moved saved passwords into the keychain: press enter to connect"
			// Only now is every password saved again, so the old items can go.
			for _, c := range conns {
				_ = keyring.Delete(legacyName, secretKey(c))
			}
			return
		}
	}
}
