package omarchy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallRefreshesBundledFilesAndPreservesShellSettings(t *testing.T) {
	config := t.TempDir()
	shell := filepath.Join(config, "omarchy", "shell.json")
	if err := os.MkdirAll(filepath.Dir(shell), 0755); err != nil {
		t.Fatal(err)
	}
	settings := []byte(`{"bar":{"position":"bottom"}}`)
	if err := os.WriteFile(shell, settings, 0600); err != nil {
		t.Fatal(err)
	}
	dir, err := Install(config)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		ID          string            `json:"id"`
		EntryPoints map[string]string `json:"entryPoints"`
	}
	if err := json.Unmarshal(manifest, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.ID != "syna.status" {
		t.Fatalf("plugin id: %s", parsed.ID)
	}
	entry := filepath.Join(dir, parsed.EntryPoints["barWidget"])
	if err := os.WriteFile(entry, []byte("old widget"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(config); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(entry)
	if err != nil || string(data) == "old widget" {
		t.Fatalf("widget not refreshed: %v", err)
	}
	data, err = os.ReadFile(shell)
	if err != nil || string(data) != string(settings) {
		t.Fatalf("shell settings changed: %s %v", data, err)
	}
	for _, lang := range []string{"en", "ru"} {
		data, err := os.ReadFile(filepath.Join(dir, "i18n", lang+".json"))
		if err != nil || !json.Valid(data) {
			t.Fatalf("invalid %s catalog: %v", lang, err)
		}
	}
}
