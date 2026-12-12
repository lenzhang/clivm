package darwin

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCloneBundle(t *testing.T) {
	template := t.TempDir()
	dest := filepath.Join(t.TempDir(), "copy")
	for _, name := range []string{"auxiliary", "disk"} {
		if err := os.WriteFile(filepath.Join(template, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := CloneAPFS(t.Context(), template, dest); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auxiliary", "disk"} {
		data, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(data) != name {
			t.Fatal(data, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dest, "disk"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(template, "disk"))
	if err != nil || string(data) != "disk" {
		t.Fatal("template changed", err)
	}
}
