package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const settingsFile = "config.json"

func readSettings(dir string) (map[string]json.RawMessage, error) {
	path := filepath.Join(dir, settingsFile)
	all := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &all)
	}
	if err != nil {
		return nil, fmt.Errorf("Einstellungen %s sind nicht lesbar: %w", path, err)
	}
	return all, nil
}

func loadSettings(dir, section string, target any) error {
	all, err := readSettings(dir)
	if err != nil || all[section] == nil {
		return err
	}
	if err := json.Unmarshal(all[section], target); err != nil {
		return fmt.Errorf("Einstellungen für %q sind nicht lesbar: %w", section, err)
	}
	return nil
}

// saveSettings replaces one section and leaves the others alone.
func saveSettings(dir, section string, v any) error {
	all, err := readSettings(dir)
	if err != nil {
		return err
	}
	if all[section], err = json.Marshal(v); err != nil {
		return err
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, settingsFile)
	if err := os.WriteFile(path+".tmp", append(data, '\n'), 0o600); err != nil { // may contain the API key
		return err
	}
	return os.Rename(path+".tmp", path)
}
