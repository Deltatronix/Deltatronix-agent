package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Config is the paired-agent state persisted to disk. apiUrl is the REST base
// (e.g. https://api.deltatronix.io); the WebSocket URL is derived from it.
type Config struct {
	APIURL     string `json:"apiUrl"`
	AgentID    string `json:"agentId"`
	AgentToken string `json:"agentToken"`
	// Leased is set once this pairing had a leased session. From then on it never
	// uses the older job protocol again (docs/leased-compute.md).
	Leased bool `json:"leased,omitempty"`
}

// A separate profile isolates QA pairing from an existing desktop connection.
func agentConfigDir() (string, error) {
	if dir := os.Getenv("DTX_AGENT_CONFIG_DIR"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", errors.New("DTX_AGENT_CONFIG_DIR must be absolute")
		}
		return filepath.Clean(dir), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "dtx-agent"), nil
}
func configPath() (string, error) {
	dir, err := agentConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func loadConfig() (Config, error) {
	var c Config
	path, err := configPath()
	if err != nil {
		return c, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(data, &c)
	return c, err
}

// deleteConfig removes the paired-agent state, returning the app to unpaired.
// A missing file is not an error (already unpaired).
func deleteConfig() error {
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func saveConfig(c Config) error {
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	// Replace the file in one step, so a crash cannot lose the pairing. A file that
	// is mounted on its own cannot be replaced and is written in place.
	if replaceConfig(path, data) == nil {
		return nil
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	// WriteFile only applies perms when creating; force 0600 on an existing file too.
	return os.Chmod(path, 0o600)
}

func replaceConfig(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*") // created with 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone once renamed into place
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// recordLeased keeps the choice of the leased protocol across a restart. A
// pairing that is no longer the saved one has nothing to start from later.
func recordLeased(cfg Config) error {
	saved, err := loadConfig()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if saved.Leased || pairingKey(saved) != pairingKey(cfg) {
		return nil
	}
	saved.Leased = true
	return saveConfig(saved)
}
