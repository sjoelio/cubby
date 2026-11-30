// cubby is a terminal database client for MySQL and Postgres.
package main

import (
	"fmt"
	"os"

	tea "github.com/charmbracelet/bubbletea"
)

func main() {
	m := newModel()
	defer m.closeAll()
	if path, err := connectionsPath(); err != nil {
		m.flash, m.failed = "Connections will not be saved: "+oneLine(err), true
	} else {
		moveErr := moveLegacyDir(path)
		m.restoreConns(path)
		if moveErr != nil {
			m.flash, m.failed = "Could not move the old "+legacyName+" connections: "+oneLine(moveErr), true
		}
	}
	if _, err := tea.NewProgram(m, tea.WithAltScreen()).Run(); err != nil {
		m.closeAll()
		fmt.Fprintln(os.Stderr, "cubby:", err)
		os.Exit(1)
	}
}
