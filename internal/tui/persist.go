package tui

import (
	"errors"

	"github.com/zalando/go-keyring"

	"cubby/internal/store"
)

// persistConns writes the connection list, if this model has a file for it. It
// returns a note for the flash when that fails: the connections stay usable until quit.
func (m *model) persistConns() string {
	if m.connsPath == "" {
		return ""
	}
	held, err := store.SaveConnections(m.connsPath, m.conns, m.secrets)
	m.secrets = held
	var kerr store.KeychainError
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
	conns, held, err := store.LoadConnections(path)
	if err != nil {
		m.flash, m.failed = "Connections will not be saved: "+oneLine(err), true
		return
	}
	m.connsPath, m.conns, m.secrets = path, conns, held
	// Without its history, completion still works: it only stops remembering joins.
	if joins, err := store.LoadJoins(store.JoinsPathBeside(path)); err == nil {
		m.joins, m.joinsPath = joins, store.JoinsPathBeside(path)
	}
	if len(conns) == 0 {
		return
	}
	m.flash = "Loaded saved connections: press enter to connect"
	// A password that is not in the keychain yet, as in a file from before it was
	// used, or one saved under the old name, moves there now.
	for _, c := range conns {
		if _, ok := held[store.SecretKey(c)]; c.Password != "" && !ok {
			if note := m.persistConns(); note != "" {
				m.flash, m.failed = m.flash+note, true
				return
			}
			m.flash = "Moved saved passwords into the keychain: press enter to connect"
			// Only now is every password saved again, so the old items can go.
			for _, c := range conns {
				_ = keyring.Delete(store.LegacyName, store.SecretKey(c))
			}
			return
		}
	}
}
