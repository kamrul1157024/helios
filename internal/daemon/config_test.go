package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// An older build made ~/.helios 0755 and config.yaml 0644, which let every
// local user read the database and any tunnel token in the config. Saving the
// config must leave both private, including when they already exist.
func TestSaveConfigKeepsHeliosDirPrivate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".helios")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Tunnel.Localxpose.AccessToken = "secret"
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]os.FileMode{dir: 0o700, configPath: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}
