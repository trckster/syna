package omarchy

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed plugin
var assets embed.FS

func Install(configHome string) (string, error) {
	dir := filepath.Join(configHome, "omarchy", "plugins", "syna.status")
	err := fs.WalkDir(assets, "plugin", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("plugin", path)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, err := assets.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
	return dir, err
}
