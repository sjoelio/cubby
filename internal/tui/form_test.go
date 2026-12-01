package tui

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFormSavesSSH(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	m := newModel()
	m.restoreConns(path)
	m.openForm()
	m.form[inName].SetValue("first")
	m.form[inSSH].SetValue(" me@bastion ")
	press(m, "ctrl+s")
	if m.screen != screenMain {
		t.Fatalf("form stayed open: %q", m.formMsg)
	}
	reopened := newModel()
	reopened.restoreConns(path)
	if len(reopened.conns) != 1 || reopened.conns[0].ssh != "me@bastion" {
		t.Fatalf("conns %+v", reopened.conns)
	}
}

func TestFormReachesAndShowsSSH(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "n")
	for range formLabels {
		press(m, "tab")
	}
	press(m, "b")
	if m.form[inSSH].Value() != "b" {
		t.Fatalf("ssh %q, opts %q", m.form[inSSH].Value(), m.form[inOpts].Value())
	}
	if !strings.Contains(m.View(), "SSH") {
		t.Fatalf("form:\n%s", m.View())
	}
}
