package harmony

import (
	"context"
	"fmt"
	"time"

	"clivm/internal/protocol"
	provider "clivm/internal/providers/harmony"
)

// VerifyDevEcoGuest is a provider.Config.VerifyGuest.
// DevEco does not expose QMP or a guest helper that could paint a marker.
// Reconnect only this emulator, then require a fresh uitest capture that
// decodes and is not one flat color, as HarmonyProvider's restore barrier
// requires. Pixels need not change: an idle home screen is static.
func VerifyDevEcoGuest(ctx context.Context, h provider.HDC) (bool, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := h.Reconnect(ctx); err != nil {
		return false, false, err
	}
	a, err := NewHarmonyAdapter(h, protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS, AppID: "com.example.app"})
	if err != nil {
		return false, false, err
	}
	var last error
	for {
		frame, err := a.CaptureFrame(ctx, 0)
		if err == nil {
			if err = provider.CheckCanaryFrame(frame.Data); err == nil {
				return true, true, nil
			}
		}
		// A capture cut short by the deadline says nothing about the display.
		if ctx.Err() == nil || last == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return true, false, fmt.Errorf("DevEco graphics canary: no usable uitest screenCap frame: %w, last capture: %v", ctx.Err(), last)
		case <-time.After(300 * time.Millisecond):
		}
	}
}
