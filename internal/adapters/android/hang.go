package android

import (
	"context"
	"fmt"
	"regexp"
	"time"

	p "clivm/internal/protocol"
)

var (
	hangDialog = regexp.MustCompile(`Window\{\S+ \S+ Application Not Responding: ([^}\s]+)\}`)
	hangPause  = 500 * time.Millisecond
)

// AnswerHangs answers "Wait" in Android's dialogs about processes that do not
// respond. A busy host makes the system's own processes too slow while they
// start, and the dialog then covers every app until someone answers it.
func (a *Adapter) AnswerHangs(ctx context.Context) error {
	var process string
	for try := range 6 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(hangPause):
			}
		}
		out, err := a.adb(ctx, "shell", "dumpsys", "window", "windows")
		if err != nil {
			return err
		}
		m := hangDialog.FindSubmatch(out)
		if m == nil {
			return nil
		}
		process = string(m[1])
		// The dialog may still be on its way in or out, so a failed tap only
		// leads to the next try.
		_, err = a.PerformAction(ctx, 0, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "aerr_wait"}})
		if ctx.Err() != nil {
			return err
		}
	}
	return fmt.Errorf("the guest shows that %s does not respond", process)
}
