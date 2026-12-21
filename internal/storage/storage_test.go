package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestClone(t *testing.T) {
	// Release builds use CGO_ENABLED=0 and must still clone on APFS.
	if runtime.GOOS == "darwin" && NewDriver().Name() != "apfs" {
		t.Fatalf("NewDriver is %s on macOS", NewDriver().Name())
	}
	for _, d := range []Driver{NewDriver(), copyDriver{}} {
		t.Run(d.Name(), func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "source")
			file := filepath.Join(src, "nested", "data")
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(os.MkdirAll(filepath.Dir(file), 0755))
			check(os.WriteFile(file, []byte("original"), 0644))
			want := MethodRegularCopy
			if runtime.GOOS == "darwin" && d.Name() == "apfs" {
				if !d.SupportsCoW(root) {
					t.Fatal("expected APFS temp volume")
				}
				want = MethodAPFSClone
			}
			fileMethod := Method("")
			reflink := runtime.GOOS == "linux" && d.Name() == "reflink"
			for _, dir := range []bool{false, true} {
				from, to, clone := file, filepath.Join(root, "file"), d.CloneFile
				if dir {
					from, to, clone = src, filepath.Join(root, "tree"), d.CloneDir
				}
				report, err := clone(t.Context(), from, to)
				check(err)
				if reflink {
					// The test filesystem may or may not support FICLONE.
					if report.Method != MethodReflink && report.Method != MethodRegularCopy {
						t.Fatalf("got %+v", report)
					}
					if !dir {
						fileMethod = report.Method
					} else if fileMethod == MethodReflink && report.Method != MethodReflink {
						t.Fatalf("directory clone did not reflink its files: %+v", report)
					}
				} else if report.Method != want {
					t.Fatalf("got %+v, want %s", report, want)
				}
				if _, err = clone(t.Context(), from, to); !errors.Is(err, os.ErrExist) {
					t.Fatalf("overwrite: %v", err)
				}
				if dir {
					to = filepath.Join(to, "nested", "data")
				}
				b, err := os.ReadFile(to)
				check(err)
				if string(b) != "original" {
					t.Fatal("bad copy")
				}
				check(os.WriteFile(to, []byte("mutated"), 0644))
				b, err = os.ReadFile(file)
				check(err)
				if string(b) != "original" {
					t.Fatal("source mutated")
				}
			}
			if _, err := d.CloneDir(t.Context(), src, filepath.Join(src, "child")); err == nil {
				t.Fatal("recursive destination accepted")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := d.CloneFile(ctx, file, filepath.Join(root, "cancelled")); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}
