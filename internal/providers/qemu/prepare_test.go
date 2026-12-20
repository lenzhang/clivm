package qemu

import (
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"64G": 64 << 30, "64GiB": 64 << 30, "40gb": 40 << 30, "65536M": 64 << 30, "1T": 1 << 40, "4096": 4096} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Error(in, got, err)
		}
	}
	for _, in := range []string{"", "G", "-1G", "1.5G", "64X", "99999999999T"} {
		if _, err := ParseSize(in); err == nil {
			t.Error("accepted", in)
		}
	}
}

func TestUSKeys(t *testing.T) {
	for r, want := range map[rune][]string{'a': {"a"}, 'P': {"shift", "p"}, '7': {"7"}, ' ': {"spc"}, ':': {"shift", "semicolon"},
		'\\': {"backslash"}, '"': {"shift", "apostrophe"}, '(': {"shift", "9"}, '\'': {"apostrophe"}, '+': {"shift", "equal"}} {
		if got, ok := usKeys(r); !ok || !slices.Equal(got, want) {
			t.Errorf("%q: %v", r, got)
		}
	}
	for _, r := range "中é\x00" {
		if _, ok := usKeys(r); ok {
			t.Errorf("typed %q", r)
		}
	}
	for _, r := range bootstrapCommand {
		if _, ok := usKeys(r); !ok {
			t.Fatalf("bootstrap command has %q", r)
		}
	}
	if len(bootstrapCommand) >= 259 {
		t.Fatal("too long for the Run box")
	}
}

func TestScreenHeuristics(t *testing.T) {
	fill := func(c color.Color) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, 64, 48))
		for y := 0; y < 48; y++ {
			for x := 0; x < 64; x++ {
				img.Set(x, y, c)
			}
		}
		return img
	}
	black, blue := fill(color.Black), fill(color.RGBA{30, 80, 160, 255})
	if !dark(black) || dark(blue) {
		t.Fatal("dark")
	}
	if changed(blue, fill(color.RGBA{40, 90, 170, 255})) != 0 || changed(blue, black) != 1 || changed(blue, nil) != 1 {
		t.Fatal("changed")
	}
	part := fill(color.RGBA{30, 80, 160, 255})
	for y := 0; y < 12; y++ {
		for x := 0; x < 64; x++ {
			part.Set(x, y, color.White)
		}
	}
	if got := changed(blue, part); got != 0.25 {
		t.Fatal(got)
	}
}

func TestPreparedRecord(t *testing.T) {
	seed, out := t.TempDir(), t.TempDir()
	if ReadPrepared(out) != nil {
		t.Fatal("record in an empty template")
	}
	os.WriteFile(filepath.Join(seed, "guest.json"), []byte(`{"app_id":"com.demo"}`), 0600)
	os.WriteFile(filepath.Join(seed, "ClivmWinHelper.exe"), []byte("MZ"), 0600)
	if err := writePrepared(seed, out, &PrepareReport{Verified: true, ClockSkewMS: -250}); err != nil {
		t.Fatal(err)
	}
	r := ReadPrepared(out)
	if r == nil || !r.Verified || r.ClockSkewMS != -250 || !strings.Contains(string(r.Guest), `"com.demo"`) || len(r.HelperSHA256) != 64 || r.PreparedAt.IsZero() {
		t.Fatal(r)
	}
}
