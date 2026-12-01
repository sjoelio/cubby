package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"cubby/internal/complete"
)

// loadJoins reads the join history. A missing file means none is kept yet.
func loadJoins(path string) (map[string]complete.JoinHistory, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]complete.JoinHistory{}, nil
	}
	if err != nil {
		return nil, err
	}
	joins := map[string]complete.JoinHistory{}
	if err := json.Unmarshal(data, &joins); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return joins, nil
}

func saveJoins(path string, joins map[string]complete.JoinHistory) error {
	data, err := json.MarshalIndent(joins, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// joinsPathBeside is the file for the join history, next to the connections file.
func joinsPathBeside(connsPath string) string {
	return filepath.Join(filepath.Dir(connsPath), "joins.json")
}
