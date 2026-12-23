package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"clivm/internal/daemon"
	"clivm/internal/version"
)

func TestCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CLIVM_SESSION", "")
	t.Setenv("CLIVM_SOCKET", "")
	if err := os.WriteFile("clivm.yaml", []byte("name: demo\ntarget: ios\napp_id: example"), 0600); err != nil {
		t.Fatal(err)
	}
	const session = `{"identity":{"session_id":"s1","epoch":5},"phase":"LEASED"}`
	const action = `{"identity":{"action_id":"save"},"execution":{"status":"applied"},"assertion":{"status":"passed"}}`
	const path = "/v1/sessions/s1/"
	for _, tc := range []struct {
		args                       []string
		route, body, reply, output string
		code                       int
	}{
		{[]string{"up", "--ttl", "1m"}, "POST /v1/sessions", `"recipe":{"name":"demo","target":"ios","app_id":"example"}`, session, "s1", 0},
		{[]string{"up", "--wait-stable", "1500ms", "--wait-foreground", "example", "--wait-visible", "Welcome", "--artifact-source", "release"}, "POST /v1/sessions", `"wait_stable_ms":1500,"wait_foreground":"example","wait_visible":"Welcome","artifact_source":"release"`, `{"identity":{"session_id":"s1"},"phase":"LEASED","app_status":"running","app_check":{"stage":"visible","failure_reason":"missing Welcome"}}`, "FAILURE=missing Welcome", 2},
		{[]string{"deploy", "s1", "test.apk", "--wait-foreground", "example", "--wait-visible", "Welcome"}, "POST " + path + "deploy", `"wait_stable_ms":1000,"wait_foreground":"example","wait_visible":"Welcome"`, `{"app_status":"exited"}`, "APP_STATUS=exited", 2},
		{[]string{"ps"}, "GET /v1/sessions", "", "[" + session + "]", "LEASED", 0},
		{[]string{"capabilities", "s2"}, "GET /v1/sessions/s2/capabilities", "", `{"capabilities":{"net":{"status":"partial"}}}`, "net partial", 0},
		{[]string{"ui", "--interactive", "--find", "OK"}, "POST " + path + "ui", `"find_text":"OK"`, `{"revision":4,"system_modal":{"status":"BLOCKING_INTERACTABLE"}}`, "[BLOCKING_INTERACTABLE", 0},
		{[]string{"act", "s1", "tap", "@e1", "--action-id", "save", "--until", "visible:OK", "--timeout", "2s"}, "POST " + path + "act", `"condition":{"kind":"visible","expr":"OK","timeout_ms":2000}`, action, "ASSERT passed", 0},
		{[]string{"act", "tap", "@e1", "--until", "OK"}, "POST " + path + "act", `"expr":"OK"`, strings.Replace(action, "passed", "not_requested", 1), "ASSERT not_requested", 2},
		{[]string{"act", "type", "@e3", "--wait", "ack", "--", "--json"}, "POST " + path + "act", `"text":"--json"`, action, "RESULT applied", 0},
		{[]string{"act", "key", "enter", "--json"}, "POST " + path + "act", `"key":"enter"`, `{"execution":{"status":"blocked"}}`, `"status":"blocked"`, 2},
		{[]string{"act", "back"}, "POST " + path + "act", `"kind":"key","target":{},"key":"Back"`, action, "RESULT applied", 0},
		{[]string{"act", "s2", "back", "--wait", "ack"}, "POST /v1/sessions/s2/act", `"key":"Back","wait":{"mode":"ack"}`, action, "RESULT applied", 0},
		{[]string{"act", "swipe", "--ref", "@e1", "--to", "200,100"}, "POST " + path + "act", `"kind":"swipe","target":{"ref":"@e1"},"to":{"x":200,"y":100`, action, "RESULT applied", 0},
		{[]string{"act", "scroll", "--name", "List", "--to", "5,10"}, "POST " + path + "act", `"kind":"scroll","target":{"name":"List"},"to":{"x":5,"y":10`, action, "RESULT applied", 0},
		{[]string{"act", "scroll", "--test-id", "list", "--to", "5,10"}, "POST " + path + "act", `"target":{"test_id":"list"},"to":{"x":5,"y":10`, action, "RESULT applied", 0},
		{[]string{"act", "scroll", "--from", "1,2", "--to", "3,4"}, "POST " + path + "act", `"from":{"x":1,"y":2,"w":0,"h":0},"to":{"x":3,"y":4`, action, "RESULT applied", 0},
		{[]string{"act", "swipe", "1,2", "3,4"}, "POST " + path + "act", `"to":{"x":3,"y":4`, action, "ACTION save", 0},
		{[]string{"act", "tap", "180,400"}, "POST " + path + "act", `"kind":"tap","target":{},"from":{"x":180,"y":400,"w":0,"h":0}`, action, "RESULT applied", 0},
		{[]string{"act", "s2", "tap", "--from", "5,6"}, "POST /v1/sessions/s2/act", `"kind":"tap","target":{},"from":{"x":5,"y":6`, action, "RESULT applied", 0},
		{[]string{"act", "launch", "demo"}, "POST " + path + "act", `"text":"demo"`, strings.Replace(action, "passed", "inconclusive", 1), "ASSERT inconclusive", 2},
		{[]string{"do", "-", "--fail-fast=false"}, "POST " + path + "do", `"fail_fast":false`, `{"completed":1,"total":1,"step_results":[` + action + `]}`, "BATCH 1/1", 0},
		{[]string{"events", "--since", "3"}, "GET " + path + "events?since=3", "", `{"cursor":5}`, "cursor=5", 0},
		{[]string{"deploy", "--mode", "clean", "s1", "app.apk"}, "POST " + path + "deploy", `"artifact_path":"app.apk"`, `{"pid":22,"build_id":"b2"}`, "build=b2 pid=22", 0},
		{[]string{"reset", "app-data"}, "POST " + path + "reset", `"scope":"app-data"`, session, "epoch=5", 0},
		{[]string{"state", "s1", "roots"}, "GET " + path + "state/roots", "", `{"roots":[{"alias":"@db","access":"ro"}]}`, "@db", 0},
		{[]string{"state", "sql", "s1", "--db", "main", "select 1"}, "POST " + path + "state/sql", `"db_path":"main","query":"select 1"`, `{"rows":[{"id":9007199254740993}]}`, "9007199254740993", 0},
		{[]string{"fixture", "apply", "empty", "--params", `{"n":1}`}, "POST " + path + "fixture", `"params":{"n":1}`, `{"applied":true}`, "applied", 0},
		{[]string{"fixture", "verify", "empty"}, "POST " + path + "fixture", `"operation":"verify"`, `{"applied":true,"verified":false}`, "verified", 2},
		{[]string{"clock", "freeze", "2026-01-01T00:00:00Z"}, "POST " + path + "clock", `"scope":"application"`, `{"current_time":"2026-01-01T00:00:00Z"}`, "2026", 0},
		{[]string{"clock", "advance", "1h"}, "POST " + path + "clock", `"advance_ms":3600000`, `{"current_time":"2026-01-01T01:00:00Z"}`, "01:00", 0},
		{[]string{"--json", "proc"}, "GET " + path + "proc", "", `{"app_id":"demo","members":[]}`, `{"app_id":"demo","members":[]}`, 0},
		{[]string{"share", "s1", "--mode", "interactive", "--ttl", "2h"}, "POST " + path + "share", `"mode":"interactive","ttl_seconds":7200`, `{"lan_url":"http://test/share"}`, "http://test/share", 0},
		{[]string{"share", "--lan", "s1"}, "POST " + path + "share", `"lan":"auto"`, `{"lan_url":"http://192.168.1.2:7332/s/x"}`, "http://192.168.1.2:7332/s/x", 0},
		{[]string{"share", "--lan=192.168.1.2", "--lan-port", "7400"}, "POST " + path + "share", `"lan":"192.168.1.2","lan_port":7400`, `{"lan_url":"http://192.168.1.2:7400/s/x"}`, "http://192.168.1.2:7400/s/x", 0},
		{[]string{"share"}, "POST " + path + "share", `"mode":"view-only"`, `{"lan_url":"http://127.0.0.1:5000/s/x"}`, "clivm share --lan", 0},
		{[]string{"share", "--stop"}, "DELETE " + path + "share", "", "", "OK", 0},
		{[]string{"extend", "s1", "--ttl", "30m"}, "POST " + path + "extend", `"ttl_seconds":1800`, session, "s1", 0},
		{[]string{"extend"}, "POST " + path + "extend", "{}", session, "s1", 0},
		{[]string{"control", "resync"}, "POST " + path + "control", `"target_owner":"RESYNC_UI"`, session, "s1", 0},
		{[]string{"down", "s2"}, "POST /v1/sessions/s2/down", "", `{"ok":true,"saved_recording":"/r/a.mp4"}`, "/r/a.mp4", 0},
		{[]string{"down"}, "POST " + path + "down", "", "", "OK", 0},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				if got := r.Method + " " + r.RequestURI; got != tc.route || !strings.Contains(string(data), tc.body) {
					t.Errorf("unexpected request %s %s", got, data)
				}
				if r.URL.Path == path+"do" && (!bytes.Contains(data, []byte(`"action_id":"`)) || !bytes.Contains(data, []byte(`"session_id":"s1"`))) {
					t.Errorf("batch %s", data)
				}
				if tc.reply == "" {
					w.WriteHeader(204)
					return
				}
				fmt.Fprint(w, tc.reply)
			}))
			defer srv.Close()
			t.Setenv("CLIVM_HOST", srv.URL)
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), tc.args, strings.NewReader("steps:\n  - action:\n      kind: tap\n      target: {ref: '@e1'}"), &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String(), tc.output) || stderr.Len() != 0 {
				t.Errorf("code %d stdout=%s stderr=%s", code, &stdout, &stderr)
			}
		})
	}
	if _, err := os.Stat(".clivm/current_session"); !os.IsNotExist(err) {
		t.Fatal("binding not cleared")
	}
}

// The reminder goes to stderr, and not to callers that parse the output.
func TestSessionEndsSoon(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Clivm-Session-Ends", "2030-01-02T03:04:05Z")
		if strings.HasSuffix(r.URL.Path, "ui") {
			w.WriteHeader(500)
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	t.Setenv("CLIVM_HOST", srv.URL)
	t.Setenv("CLIVM_SOCKET", "")
	for args, want := range map[string]bool{"proc s1": true, "ui s1": true, "--json proc s1": false, "--json ui s1": false} {
		var stdout, stderr bytes.Buffer
		run(t.Context(), strings.Fields(args), strings.NewReader(""), &stdout, &stderr)
		if got := strings.Contains(stderr.String(), "clivm extend s1"); got != want {
			t.Errorf("%s: stderr %q", args, &stderr)
		}
	}
}

func TestInvalidCommands(t *testing.T) {
	t.Setenv("CLIVM_SESSION", "s")
	t.Setenv("CLIVM_SOCKET", "")
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected RPC") }))
	defer server.Close()
	t.Setenv("CLIVM_HOST", server.URL)
	for _, args := range []string{"act type @e1", "act tap", "act key enter --wait until", "act back --key Enter", "act swipe a b", "act swipe --to 1,2", "act scroll --ref @e1", "clock advance today", "clock freeze now", "state sql", "fixture apply abc --params bad", "share --mode typo", "share --lan-port 7400", "reset bad", "do -", "deploy --bad", "deploy test.apk --wait-stable -1s", "up --wait-stable 1ns"} {
		var stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--json"}, strings.Fields(args)...), strings.NewReader(""), io.Discard, &stderr); code != 1 || !json.Valid(stderr.Bytes()) {
			t.Errorf("%q: %d %s", args, code, &stderr)
		}
	}
}

func TestOfflineCommands(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("CLIVM_HOST_CONFIG", root+"/host.json")
	t.Setenv("CLIVM_OPENHARMONY_DIR", root+"/ohos")
	t.Setenv("PATH", root)
	t.Setenv("ANDROID_HOME", root)
	t.Setenv("ANDROID_SDK_ROOT", root)
	t.Setenv("CLIVM_SOCKET", root+"/missing.sock")
	t.Setenv("CLIVM_SESSION", "stale")
	for _, tc := range []struct {
		args string
		want string
		code int
	}{
		{"doctor --target harmonyos", "clivm setup --target harmonyos", 0},
		{"doctor --json --target harmonyos", `"status":"missing"`, 0},
		{"--json setup --dry-run --target harmonyos", `"dry_run":true`, 0},
		{"setup --target harmonyos --dir here --dry-run --from-emulator-zip img --from-sdk-archive sdk --force", "Use img", 0},
		{"doctor --session stale", "", 1},
		{"setup --dry-run", "Setup all (dry run)", 0},
		{"setup --target all --dry-run --download", "oniro_emulator", 0},
		{"setup --target android --avd Phone --dry-run", "Phone", 0},
		{"doctor --target bad", "", 1},
	} {
		var out, stderr bytes.Buffer
		code := run(t.Context(), strings.Fields(tc.args), strings.NewReader(""), &out, &stderr)
		if code != tc.code || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s = %d, %s %s", tc.args, code, &out, &stderr)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) > 0 {
		t.Fatal("offline command wrote files", entries, err)
	}
}

func TestTemplateMediaCommands(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("CLIVM_HOST_CONFIG", root+"/host.json")
	t.Setenv("PATH", root)
	for _, tc := range []struct{ target, kind string }{{"windows", "iso"}, {"macos", "ipsw"}} {
		empty := []string{"template", "build", "--name", "empty", "--target", tc.target, "--from-" + tc.kind, "", "--out", root}
		if run(t.Context(), empty, nil, io.Discard, io.Discard) != 1 {
			t.Fatal("accepted empty media path")
		}
		path := "input." + tc.kind
		if err := os.WriteFile(path, []byte("media"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"template", "build", "--name", tc.target, "--target", tc.target, "--from-" + tc.kind, path, "--out", root},
			{"template", "inspect", tc.target, "--dir", root, "--json"},
		} {
			var out, stderr bytes.Buffer
			if code := run(t.Context(), args, nil, &out, &stderr); code != 0 || !strings.Contains(out.String(), tc.kind) || !strings.Contains(out.String(), "Boot") && !strings.Contains(out.String(), "Restore") {
				t.Fatalf("%v = %d %s %s", args, code, &out, &stderr)
			}
		}
	}
}

func TestSnapshotRecipeOverrides(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CLIVM_SOCKET", "")
	if err := os.WriteFile("clivm.yaml", []byte("snapshot: base-os\nartifact_path: auto.apk\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ args, recipeArtifact, explicitArtifact, snapshot string }{
		{"up", "auto.apk", "", ""},
		{"up --snapshot saved", "", "", "saved"},
		{"up --snapshot saved --artifact new.apk", "auto.apk", "new.apk", "saved"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Snapshot string
					Artifact string `json:"artifact_path"`
					Recipe   struct {
						Snapshot string
						Artifact string `json:"artifact_path"`
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Snapshot != tc.snapshot || req.Recipe.Snapshot != "base-os" || req.Recipe.Artifact != tc.recipeArtifact || req.Artifact != tc.explicitArtifact {
					t.Errorf("%+v %v", req, err)
				}
				fmt.Fprint(w, `{"identity":{"session_id":"s"},"snapshot":"saved"}`)
			}))
			defer srv.Close()
			t.Setenv("CLIVM_HOST", srv.URL)
			var out bytes.Buffer
			if run(t.Context(), strings.Fields(tc.args), nil, &out, &out) != 0 || !strings.Contains(out.String(), "snapshot=saved") {
				t.Fatal(out.String())
			}
		})
	}
}

func TestVersionAndUpgradeOffline(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("CLIVM_HOST", "")
	t.Setenv("CLIVM_SOCKET", "missing.sock")
	t.Setenv("CLIVM_AUTOSTART", "1")
	t.Setenv("PATH", root)
	t.Setenv("CLIVM_FORCE", "")
	for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
		var out, stderr bytes.Buffer
		code := run(t.Context(), args, nil, &out, &stderr)
		if code != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "cli_version: "+version.Version) || strings.Contains(out.String(), "daemon_") {
			t.Fatalf("%v => %d %s %s", args, code, &out, &stderr)
		}
	}
	info := version.Current()
	var out, stderr bytes.Buffer
	code := run(t.Context(), []string{"--json", "version"}, nil, &out, &stderr)
	var fields map[string]string
	if code != 0 || stderr.Len() != 0 || json.Unmarshal(out.Bytes(), &fields) != nil || len(fields) != 4 ||
		fields["cli_version"] != info.Version || fields["commit"] != info.Commit || fields["goos"] != info.GOOS || fields["goarch"] != info.GOARCH {
		t.Fatalf("code %d stdout=%s stderr=%s", code, &out, &stderr)
	}

	for _, name := range []string{"upgrade", "update"} {
		out.Reset()
		args := []string{name, "--json", "--check", "--version", "v99.0.0", "--dir", "absent", "--repo", "test/repo", "--force", "--no-skill-refresh", "--no-restart"}
		code := run(t.Context(), args, nil, &out, &stderr)
		if code != 0 || stderr.Len() != 0 || !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"target_version":"v99.0.0"`) || !strings.Contains(out.String(), `"installed":false`) {
			t.Fatalf("%v => %d %s %s", args, code, &out, &stderr)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected files: %v %v", entries, err)
	}
}

func TestVersionDaemon(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", ".")
	t.Setenv("CLIVM_SOCKET", "~/daemon.sock")
	t.Setenv("CLIVM_HOST", "")
	d := daemon.New(daemon.Registry{})
	defer d.Close()
	for _, tc := range []struct {
		name, daemonVersion string
		mismatch            bool
	}{
		{"matching", version.Version, false},
		{"old", "v0.0.1-old", true},
		{"legacy", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/health" || r.Method != "GET" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				response := map[string]string{"status": "ok"}
				if tc.daemonVersion != "" {
					response["version"] = tc.daemonVersion
				}
				json.NewEncoder(w).Encode(response)
			})
			if tc.name == "matching" {
				handler = d.Handler()
			}
			ln, err := net.Listen("unix", "daemon.sock")
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewUnstartedServer(handler)
			srv.Listener.Close()
			srv.Listener = ln
			srv.Start()
			defer srv.Close()
			var out, stderr bytes.Buffer
			code := run(t.Context(), []string{"version", "--json"}, nil, &out, &stderr)
			var got versionReport
			if code != 0 || stderr.Len() != 0 || json.Unmarshal(out.Bytes(), &got) != nil || got.DaemonVersion == nil ||
				*got.DaemonVersion != tc.daemonVersion || got.DaemonMismatch != tc.mismatch || got.CLIVersion != version.Version {
				t.Fatalf("code %d stdout=%s stderr=%s", code, &out, &stderr)
			}
			out.Reset()
			code = run(t.Context(), []string{"-v"}, nil, &out, &stderr)
			if code != 0 || !strings.Contains(out.String(), "daemon_version: "+tc.daemonVersion) || strings.Contains(out.String(), "restart clivmd") != tc.mismatch {
				t.Fatalf("code %d stdout=%s stderr=%s", code, &out, &stderr)
			}
		})
	}
}
