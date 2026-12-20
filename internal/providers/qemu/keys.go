package qemu

import (
	"context"
	"fmt"
	"time"
)

// SendKeys presses QEMU key codes together and releases them in reverse
// order, like a key combination on a physical keyboard. QEMU names keys by
// qcode, for example "meta_l", "ctrl", "shift", "ret" or "a".
func (c *QMPClient) SendKeys(ctx context.Context, keys ...string) error {
	event := func(key string, down bool) map[string]any {
		return map[string]any{"type": "key", "data": map[string]any{
			"down": down, "key": map[string]any{"type": "qcode", "data": key}}}
	}
	var press, release []any
	for i, key := range keys {
		press = append(press, event(key, true))
		release = append(release, event(keys[len(keys)-1-i], false))
	}
	if err := c.Execute(ctx, "input-send-event", map[string]any{"events": press}, nil); err != nil {
		return err
	}
	// Some guests drop a key whose release arrives in the same input frame.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Millisecond):
	}
	return c.Execute(ctx, "input-send-event", map[string]any{"events": release}, nil)
}

// TypeText types printable ASCII as a US keyboard layout would produce it.
func (c *QMPClient) TypeText(ctx context.Context, text string) error {
	for _, r := range text {
		keys, ok := usKeys(r)
		if !ok {
			return fmt.Errorf("cannot type %q with a US keyboard layout", r)
		}
		if err := c.SendKeys(ctx, keys...); err != nil {
			return err
		}
	}
	return nil
}

var (
	usPlain = map[rune]string{
		' ': "spc", '\n': "ret", '\t': "tab", '`': "grave_accent", '-': "minus", '=': "equal",
		'[': "bracket_left", ']': "bracket_right", '\\': "backslash", ';': "semicolon",
		'\'': "apostrophe", ',': "comma", '.': "dot", '/': "slash",
	}
	usShifted = map[rune]string{
		'~': "grave_accent", '!': "1", '@': "2", '#': "3", '$': "4", '%': "5", '^': "6",
		'&': "7", '*': "8", '(': "9", ')': "0", '_': "minus", '+': "equal", '{': "bracket_left",
		'}': "bracket_right", '|': "backslash", ':': "semicolon", '"': "apostrophe",
		'<': "comma", '>': "dot", '?': "slash",
	}
)

func usKeys(r rune) ([]string, bool) {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return []string{string(r)}, true
	case r >= 'A' && r <= 'Z':
		return []string{"shift", string(r - 'A' + 'a')}, true
	}
	if key, ok := usPlain[r]; ok {
		return []string{key}, true
	}
	if key, ok := usShifted[r]; ok {
		return []string{"shift", key}, true
	}
	return nil, false
}
