package daemon

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	p "clivm/internal/protocol"
)

func TestSessionNames(t *testing.T) {
	d, _, _ := rig(t)
	h := d.Handler()
	start := func(dir, name string) string {
		t.Helper()
		info, err := d.Up(t.Context(), p.UpRequest{WorkspaceDir: dir, SessionName: name})
		if err != nil || info.Name != name {
			t.Fatal(info.Name, err)
		}
		return info.Identity.SessionID
	}
	call := func(dir, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, p.RouteSessionByID+path, strings.NewReader(body))
		r.Header.Set(p.HeaderWorkspace, url.PathEscape(dir))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	one, two := start("/项目/a", "sender"), start("/b", "sender")
	three := start("/b", "收件人")
	for i, s := range d.List() {
		if want := []string{one, two, three}[i]; s.Identity.SessionID != want {
			t.Errorf("listed %s at %d, want %s", s.Name, i, want)
		}
	}
	for _, tc := range []struct{ dir, ref, want string }{
		{"/项目/a", "sender", one},
		{"/b", "sender", two},
		{"/b", one, one},
		{"/b", url.PathEscape("收件人"), "收件人"},
		{"/c", url.PathEscape("收件人"), "收件人"}, // the only one of that name
	} {
		if code, body := call(tc.dir, "GET", tc.ref, ""); code != 200 || !strings.Contains(body, tc.want) {
			t.Errorf("%s in %s: %d %s", tc.ref, tc.dir, code, body)
		}
	}
	if code, body := call("/c", "GET", "sender", ""); code != 409 || !strings.Contains(body, one) || !strings.Contains(body, two) {
		t.Error(code, body)
	}
	// Requests may name the session in their body, too.
	if code, body := call("/b", "POST", "sender/do", `{"session_id":"sender","steps":[{"action":{"session_id":"sender","kind":"tap","action_id":"a"}}]}`); code != 200 || !strings.Contains(body, `"applied"`) {
		t.Error(code, body)
	}
	if code, body := call("/b", "POST", "sender/act", `{"session_id":"sender","kind":"tap","action_id":"b"}`); code != 200 || !strings.Contains(body, `"applied"`) {
		t.Error(code, body)
	}
	if code, body := call("/b", "POST", "sender/do", `{"steps":[{"on":"x","expect":{"kind":"visible","expr":"OK"}}]}`); code != 400 {
		t.Error(code, body)
	}

	if _, err := d.Up(t.Context(), p.UpRequest{WorkspaceDir: "/b", SessionName: "sender"}); err == nil || !strings.Contains(err.Error(), two) {
		t.Error("a name was given twice:", err)
	}
	for _, bad := range []string{"all", "a b", "a,b", "../x", "-x", "x.y", one} {
		if _, err := d.Up(t.Context(), p.UpRequest{SessionName: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if code, body := call("/b", "POST", "sender/down", ""); code != 200 || !strings.Contains(body, two) {
		t.Error(code, body)
	}
	if code, body := call("/b", "GET", "sender", ""); code != 200 || !strings.Contains(body, one) {
		t.Error("not the one that is left:", code, body)
	}
	call("/b", "POST", one+"/down", "")
	if code, body := call("/b", "GET", "sender", ""); code != 404 || !strings.Contains(body, "ended at") {
		t.Error(code, body)
	}
	start("/b", "sender") // free again
	if len(d.starting) != 0 {
		t.Error(d.starting)
	}
}
