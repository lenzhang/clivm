package providers

import (
	"slices"
	"testing"
)

func TestSplitArgs(t *testing.T) {
	for in, want := range map[string][]string{
		"":                                   nil,
		"  -memory 4096\t-cores 4 ":          {"-memory", "4096", "-cores", "4"},
		`-prop 'persist.sys.locale=en US'`:   {"-prop", "persist.sys.locale=en US"},
		`-dns-server "8.8.8.8,1.1.1.1" a\ b`: {"-dns-server", "8.8.8.8,1.1.1.1", "a b"},
		`-feature ''`:                        {"-feature", ""},
		` -drive "if=none,id=iso,media=cdrom,file=/Volumes/My Disk/virtio-win.iso"  -device 'usb-storage,drive=iso' `: {"-drive", "if=none,id=iso,media=cdrom,file=/Volumes/My Disk/virtio-win.iso", "-device", "usb-storage,drive=iso"},
	} {
		if got, err := SplitArgs(in); err != nil || !slices.Equal(got, want) {
			t.Fatalf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{`-prop 'unterminated`, `-prop "x`, `trailing\`} {
		if _, err := SplitArgs(in); err == nil {
			t.Fatal(in)
		}
	}
}
