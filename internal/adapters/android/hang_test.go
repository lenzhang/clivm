package android

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAnswerHangs(t *testing.T) {
	defer func(d time.Duration) { hangPause = d }(hangPause)
	hangPause = time.Millisecond
	const dialog = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" text="Close app" resource-id="android:id/aerr_close" class="android.widget.Button" package="android" content-desc="" clickable="true" enabled="true" bounds="[50,652][670,748]" /><node index="1" text="Wait" resource-id="android:id/aerr_wait" class="android.widget.Button" package="android" content-desc="" clickable="true" enabled="true" bounds="[50,748][670,844]" /></hierarchy>`
	for _, tc := range []struct {
		name         string
		hung, needed int // dialogs, and taps that each of them needs
		ok           bool
	}{{"calm", 0, 0, true}, {"two dialogs", 2, 1, true}, {"stays", 1, 100, false}} {
		left, taps := tc.hung, 0
		a := &Adapter{Serial: "emulator-5554", Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch cmd := strings.Join(args[2:], " "); {
			case cmd == "shell dumpsys window windows":
				if left == 0 {
					return []byte("  Window #5 Window{f095465 u0 com.android.settings/.Settings}:\n"), nil
				}
				return []byte("  Window #5 Window{f095465 u0 Application Not Responding: com.android.systemui}:\n"), nil
			case strings.Contains(cmd, "uiautomator"):
				return []byte(dialog), nil
			case strings.HasPrefix(cmd, "shell input tap "):
				if cmd != "shell input tap 360 796" {
					t.Errorf("%s: %s", tc.name, cmd)
				}
				if taps++; taps%tc.needed == 0 {
					left--
				}
			}
			return nil, nil
		}}
		err := a.AnswerHangs(t.Context())
		if (err == nil) != tc.ok || err != nil && !strings.Contains(err.Error(), "com.android.systemui") {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.ok && taps != tc.hung {
			t.Errorf("%s: %d taps", tc.name, taps)
		}
	}
}
