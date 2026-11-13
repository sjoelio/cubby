package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// savedConnection is one connection as stored on disk. The password is plaintext,
// as in ~/.pgpass, so the file must stay readable by its owner only.
type savedConnection struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	Port     string `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Database string `json:"database"`
	Options  string `json:"options"`
	SSH      string `json:"ssh"`
	ReadOnly bool   `json:"read_only"`
}

// connectionsPath returns ~/.config/dbtui/connections.json. os.UserConfigDir is not used
// because on macOS it points to ~/Library/Application Support.
func connectionsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "dbtui", "connections.json"), nil
}

// loadConnections reads the saved connections. A missing file means none are saved.
func loadConnections(path string) ([]connection, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var saved []savedConnection
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	conns := make([]connection, len(saved))
	for i, s := range saved {
		conns[i] = connection{
			name: s.Name, kind: s.Kind, host: s.Host, port: s.Port,
			user: s.User, password: s.Password, database: s.Database, options: s.Options, ssh: s.SSH, readOnly: s.ReadOnly,
		}
	}
	return conns, nil
}

// saveConnections replaces the file in one step, so that a crash cannot leave half of it.
func saveConnections(path string, conns []connection) error {
	saved := make([]savedConnection, len(conns))
	for i, c := range conns {
		saved[i] = savedConnection{
			Name: c.name, Kind: c.kind, Host: c.host, Port: c.port,
			User: c.user, Password: c.password, Database: c.database, Options: c.options, SSH: c.ssh, ReadOnly: c.readOnly,
		}
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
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
	if err := saveConnections(m.connsPath, m.conns); err != nil {
		return " (not saved: " + oneLine(err) + ")"
	}
	return ""
}

// restoreConns loads the saved connections into the model. If the file cannot be read,
// the model stops saving, so that it does not overwrite connections it could not load.
func (m *model) restoreConns(path string) {
	conns, err := loadConnections(path)
	if err != nil {
		m.flash, m.failed = "Connections will not be saved: "+oneLine(err), true
		return
	}
	m.connsPath = path
	m.conns = conns
	// Without its history, completion still works: it only stops remembering joins.
	if joins, err := loadJoins(joinsPathBeside(path)); err == nil {
		m.joins, m.joinsPath = joins, joinsPathBeside(path)
	}
	if len(conns) > 0 {
		m.flash = "Loaded saved connections: press enter to connect"
	}
}
