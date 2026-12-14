package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	commoncfg "syna/internal/common/config"
)

func TestPanelInstallPlacesWidgetBeforeConfiguringBinary(t *testing.T) {
	dir := t.TempDir()
	omarchy := filepath.Join(dir, "omarchy")
	script := `#!/bin/sh
case "$1:$2" in
 plugin:validate) test -f "$3/manifest.json" ;;
 bar:put) printf placed > "$PANEL_TEST_PLACED" ;;
 bar:set)
  test -f "$PANEL_TEST_PLACED" || exit 1
  test "$3" = syna.status && test "$4" = binary || exit 1
  printf '%s' "$5" > "$PANEL_TEST_BINARY"
  ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(omarchy, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("PANEL_TEST_PLACED", filepath.Join(dir, "placed"))
	t.Setenv("PANEL_TEST_BINARY", filepath.Join(dir, "binary"))
	config := filepath.Join(dir, "config", "syna")
	if err := panelCommand(commoncfg.ClientPaths{ConfigDir: config}, []string{"install"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "binary"))
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != exe {
		t.Fatalf("binary = %s want %s", data, exe)
	}
}

func TestPanelInstallRequiresOmarchyAndValidArguments(t *testing.T) {
	if err := panelCommand(commoncfg.ClientPaths{}, nil); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("error: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := panelCommand(commoncfg.ClientPaths{}, []string{"install"}); err == nil || !strings.Contains(err.Error(), "Omarchy") {
		t.Fatalf("error: %v", err)
	}
}
