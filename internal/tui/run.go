// Package tui is cubby's terminal interface: the Bubble Tea model, its keys and its views.
package tui

import (
	tea "github.com/charmbracelet/bubbletea"

	"cubby/internal/store"
)

// Run shows the interface until the user quits.
func Run() error {
	m := newModel()
	defer m.closeAll()
	if path, err := store.ConnectionsPath(); err != nil {
		m.flash, m.failed = "Connections will not be saved: "+oneLine(err), true
	} else {
		moveErr := store.MoveLegacyDir(path)
		m.restoreConns(path)
		if moveErr != nil {
			m.flash, m.failed = "Could not move the old "+store.LegacyName+" connections: "+oneLine(moveErr), true
		}
	}
	_, err := tea.NewProgram(m, tea.WithAltScreen()).Run()
	return err
}
