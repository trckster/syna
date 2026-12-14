package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"syna/internal/client/omarchy"
	commoncfg "syna/internal/common/config"
)

func panelCommand(paths commoncfg.ClientPaths, args []string) error {
	if len(args) != 1 || args[0] != "install" {
		return errors.New("usage: syna panel install")
	}
	if _, err := exec.LookPath("omarchy"); err != nil {
		return errors.New("the Omarchy shell is required for the Syna panel")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	dir, err := omarchy.Install(filepath.Dir(paths.ConfigDir))
	if err != nil {
		return err
	}
	for _, command := range [][]string{
		{"plugin", "validate", dir},
		{"bar", "put", "syna.status", "--section", "right"},
		{"bar", "set", "syna.status", "binary", executable},
	} {
		cmd := exec.Command("omarchy", command...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("configure Omarchy panel: %w", err)
		}
	}
	fmt.Println("Syna panel installed. Click its bar indicator for details.")
	return nil
}
