package tui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"cubby/internal/db"
)

var (
	connTypes  = []string{"MySQL", "Postgres"}
	connPorts  = []string{"3306", "5432"}
	formLabels = []string{"Name", "Host", "Port", "User", "Password", "Database", "Options", "SSH"}
)

const (
	inName = iota
	inHost
	inPort
	inUser
	inPass
	inDB
	inOpts
	inSSH
)

const (
	formTypePos     = 1
	formReadOnlyPos = 9
)

func (m *model) openForm() tea.Cmd {
	m.form = make([]textinput.Model, len(formLabels))
	for i := range m.form {
		m.form[i] = newInput("")
		m.form[i].Width = 30
	}
	m.form[inPass].EchoMode = textinput.EchoPassword
	m.form[inPass].EchoCharacter = '•'
	m.form[inHost].SetValue("127.0.0.1")
	m.form[inPort].SetValue(connPorts[0])
	m.form[inOpts].Placeholder = "key=value&key=value"
	m.form[inSSH].Placeholder = "user@host or ssh config name"
	m.formType, m.formPos, m.formMsg, m.formOK = 0, 0, "", false
	m.formReadOnly, m.formEdit = false, -1
	m.screen = screenConn
	return m.form[inName].Focus()
}

// editConnection opens the form on connection i. Saving a change closes its session,
// so it refuses while that would lose unsaved work or an open transaction.
func (m *model) editConnection(i int) tea.Cmd {
	c := m.conns[i]
	if i == m.activeConn && m.refuseSwitch("editing the connection") {
		return nil
	}
	if sess := c.Session(); sess != nil && sess.InTransaction() {
		m.flash, m.failed = "A transaction is open on "+c.Name+": run COMMIT or ROLLBACK first", true
		return nil
	}
	cmd := m.openForm()
	for input, value := range map[int]string{
		inName: c.Name, inHost: c.Host, inPort: c.Port, inUser: c.User, inPass: c.Password,
		inDB: c.Database, inOpts: c.Options, inSSH: c.SSH,
	} {
		m.form[input].SetValue(value)
	}
	m.formType = max(slices.Index(connTypes, c.Kind), 0)
	m.formReadOnly, m.formEdit = c.ReadOnly, i
	return cmd
}

// saveEdit applies the form to the edited connection. A session keeps the settings it
// opened with, so any change but the name closes it, and the next connect uses the new ones.
func (m *model) saveEdit() {
	i := m.formEdit
	old, c := m.conns[i], m.formConnection()
	renamed := old
	renamed.Name, renamed.DB, renamed.Opened, renamed.Connected = c.Name, nil, nil, false
	text := "Saved " + c.Name
	if renamed == c {
		c.DB, c.Opened, c.Connected = old.DB, old.Opened, old.Connected
	} else if old.DB != nil {
		old.Close()
		if i == m.activeConn {
			m.leaveConnection()
		}
		text += ": press enter to connect"
	}
	m.conns[i] = c
	m.screen, m.focus = screenMain, focusSidebar
	m.selectConnRow(i)
	note := m.persistConns()
	m.flash, m.failed = text+note, note != ""
}

// formPositions lists the rows of the form.
func (m *model) formPositions() []int {
	return []int{0, formTypePos, 2, 3, 4, 5, 6, 7, 8, formReadOnlyPos}
}

// formInput maps the focused form row to its input, or -1 for a row without one.
func (m *model) formInput() int {
	switch {
	case m.formPos == 0:
		return inName
	case m.formPos == formTypePos || m.formPos == formReadOnlyPos:
		return -1
	}
	return m.formPos - 1
}

func (m *model) moveForm(delta int) tea.Cmd {
	if idx := m.formInput(); idx >= 0 {
		m.form[idx].Blur()
	}
	pos := m.formPositions()
	at := 0
	for i, p := range pos {
		if p == m.formPos {
			at = i
		}
	}
	m.formPos = pos[(at+delta+len(pos))%len(pos)]
	if idx := m.formInput(); idx >= 0 {
		return m.form[idx].Focus()
	}
	return nil
}

func (m *model) validateForm() string {
	if strings.TrimSpace(m.form[inName].Value()) == "" {
		return "Name is required"
	}
	if strings.TrimSpace(m.form[inHost].Value()) == "" {
		return "Host is required"
	}
	if _, _, err := db.ConnectionDSN(m.formConnection()); err != nil {
		return oneLine(err)
	}
	return ""
}

// formConnection builds a connection from the form's current values.
func (m *model) formConnection() db.Connection {
	value := func(i int) string { return strings.TrimSpace(m.form[i].Value()) }
	c := db.Connection{
		Name:     value(inName),
		Kind:     connTypes[m.formType],
		Host:     value(inHost),
		Port:     value(inPort),
		User:     value(inUser),
		Database: value(inDB),
		Options:  value(inOpts),
		SSH:      value(inSSH),
		ReadOnly: m.formReadOnly,
		// Spaces can be part of a password.
		Password: m.form[inPass].Value(),
	}
	if c.Port == "" {
		c.Port = connPorts[m.formType]
	}
	return c
}

func (m *model) updateForm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.screen = screenMain
		return m, nil
	case "tab", "enter", "down":
		return m, m.moveForm(1)
	case "shift+tab", "up":
		return m, m.moveForm(-1)
	case "ctrl+t":
		if e := m.validateForm(); e != "" {
			m.formMsg, m.formOK = e, false
			return m, nil
		}
		if m.running {
			m.formMsg, m.formOK = "A query is running: wait or cancel it first", false
			return m, nil
		}
		c := m.formConnection()
		m.formMsg = ""
		return m, m.begin("Testing connection", 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
			err := db.CheckConnection(ctx, c)
			return func(m *model) tea.Cmd {
				if err != nil {
					m.formMsg, m.formOK = oneLine(err), false
					return nil
				}
				m.formMsg, m.formOK = "Connected", true
				return nil
			}
		})
	case "ctrl+s":
		if e := m.validateForm(); e != "" {
			m.formMsg, m.formOK = e, false
			return m, nil
		}
		if m.formEdit >= 0 {
			m.saveEdit()
			return m, nil
		}
		m.conns = append(m.conns, m.formConnection())
		m.screen = screenMain
		m.focus = focusSidebar
		m.selectConnRow(len(m.conns) - 1)
		note := m.persistConns()
		m.flash, m.failed = "Added "+m.conns[len(m.conns)-1].Name+": press enter to connect"+note, note != ""
		return m, nil
	}
	if m.formPos == formTypePos {
		switch msg.String() {
		case "left", "h":
			m.setFormType((m.formType + len(connTypes) - 1) % len(connTypes))
		case "right", "l", " ":
			m.setFormType((m.formType + 1) % len(connTypes))
		}
		return m, nil
	}
	if m.formPos == formReadOnlyPos {
		switch msg.String() {
		case "left", "h", "right", "l", " ":
			m.formReadOnly = !m.formReadOnly
		}
		return m, nil
	}
	idx := m.formInput()
	var cmd tea.Cmd
	m.form[idx], cmd = m.form[idx].Update(msg)
	return m, cmd
}

func (m *model) setFormType(t int) {
	if m.form[inPort].Value() == connPorts[m.formType] {
		m.form[inPort].SetValue(connPorts[t])
	}
	m.formType = t
}

func (m *model) viewForm() string {
	focusLabel := lipgloss.NewStyle().Foreground(cCyan).Bold(true)
	field := func(pos int, label string, input textinput.Model) string {
		style := muted
		if m.formPos == pos {
			style = focusLabel
		}
		return style.Render(fit(label, 10)) + input.View()
	}
	title := "New connection"
	if m.formEdit >= 0 {
		title = "Edit connection"
	}
	lines := []string{bold.Render(title), "", field(0, "Name", m.form[inName])}

	var opts []string
	for i, name := range connTypes {
		if i == m.formType {
			opts = append(opts, lipgloss.NewStyle().Foreground(cInk).Background(cCyan).Bold(true).Render(" "+name+" "))
		} else {
			opts = append(opts, muted.Render(" "+name+" "))
		}
	}
	typeLabel := muted
	if m.formPos == formTypePos {
		typeLabel = focusLabel
	}
	lines = append(lines, typeLabel.Render(fit("Type", 10))+strings.Join(opts, " "))

	lines = append(lines,
		field(2, "Host", m.form[inHost]),
		field(3, "Port", m.form[inPort]),
		field(4, "User", m.form[inUser]),
		field(5, "Password", m.form[inPass]),
		field(6, "Database", m.form[inDB]),
		field(7, "Options", m.form[inOpts]),
		field(8, "SSH", m.form[inSSH]))
	readOnlyLabel, readOnlyBox := muted, "[ ] no"
	if m.formPos == formReadOnlyPos {
		readOnlyLabel = focusLabel
	}
	if m.formReadOnly {
		readOnlyBox = "[x] yes"
	}
	lines = append(lines, readOnlyLabel.Render(fit("Read-only", 10))+fg.Render(readOnlyBox))
	lines = append(lines, "")
	switch {
	case m.busy != "":
		lines = append(lines, lipgloss.NewStyle().Foreground(cAmber).Render(m.busy+": press esc to cancel"), "")
	case m.formMsg != "":
		color, mark := cPink, "✗ "
		if m.formOK {
			color, mark = cGreen, "✓ "
		}
		// Server errors can be long. Wrap them, and keep the form on screen.
		wrapped := strings.Split(lipgloss.NewStyle().Foreground(color).Width(max(m.w-10, 20)).Render(mark+m.formMsg), "\n")
		lines = append(lines, wrapped[:min(len(wrapped), max(m.h-19, 1))]...)
		lines = append(lines, "")
	}
	key := func(k, label string) string {
		return lipgloss.NewStyle().Foreground(cCyan).Bold(true).Render(k) + muted.Render(" "+label)
	}
	lines = append(lines, strings.Join([]string{key("^T", "test"), key("^S", "save"), key("tab", "next"), key("esc", "cancel")}, "   "))
	return modal(strings.Join(lines, "\n"), cCyan)
}
