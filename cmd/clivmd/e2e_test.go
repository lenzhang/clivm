package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/client"
	p "clivm/internal/protocol"
	"clivm/internal/providers/unixnu"
	"clivm/internal/share"
	"clivm/internal/storage"
)

func TestEndToEndCLIVM(t *testing.T) {
	binDir := t.TempDir()
	cliBin := filepath.Join(binDir, "clivm")
	build := exec.Command("go", "build", "-o", cliBin, "clivm/cmd/clivm")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build clivm CLI: %v\n%s", err, out)
	}

	// 1. Start stateless team relay server (simulates NAT traversal for clivm share).
	relaySrv := httptest.NewServer(share.NewRelayServer())
	defer relaySrv.Close()

	// 2. Start clivmd with isolated Unix control socket + isolated share preview listener.
	workDir := t.TempDir()
	isolateDaemon(t, workDir)
	sockPath := filepath.Join(workDir, "d.sock")
	shareLN, shareMgr, err := startShareListener("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("startShareListener: %v", err)
	}
	defer shareLN.Close()

	reg := buildDefaultRegistry(shareMgr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	daemonDone := make(chan error, 1)
	go func() {
		daemonDone <- runWithShare(ctx, sockPath, "", reg, shareLN, shareMgr)
	}()

	// Wait for Unix control socket to accept connections.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, dErr := net.Dial("unix", sockPath); dErr == nil {
			_ = c.Close()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	runCLI := func(args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(cliBin, args...)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(), p.EnvSocketPath+"="+sockPath)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			var exitErr *exec.ExitError
			if ok := os.IsExist(err); !ok {
				if ee, ok2 := err.(*exec.ExitError); ok2 {
					exitErr = ee
					code = exitErr.ExitCode()
				} else {
					t.Fatalf("exec clivm %v: %v", args, err)
				}
			}
		}
		return stdout.String(), stderr.String(), code
	}

	// 3. Agent acquires environment (auto-binds .clivm/current_session in workDir).
	out, errOut, code := runCLI("--json", "up", "--target", "ios", "--provider", "torture", "--app-id", "dev.clivm.torture")
	if code != 0 {
		t.Fatalf("clivm up failed (code=%d): %s / %s", code, out, errOut)
	}
	var sess p.SessionInfo
	if err := json.Unmarshal([]byte(out), &sess); err != nil {
		t.Fatalf("decode SessionInfo: %v\n%s", err, out)
	}
	if sess.Phase != p.PhaseLeased || sess.Identity.Epoch != 1 {
		t.Fatalf("unexpected initial session state: %+v", sess)
	}

	// 4. Inspect UI in compact Agent format (must be concise < 500 tokens & not hang on countdown).
	uiText, errOut, code := runCLI("ui")
	if code != 0 {
		t.Fatalf("clivm ui failed: %s / %s", uiText, errOut)
	}
	if !strings.Contains(uiText, "@e_submit") || len(uiText) > 2000 {
		t.Fatalf("unexpected UI output (len=%d):\n%s", len(uiText), uiText)
	}

	// 5. Closed-loop actions + non-idempotent action_id deduplication + SQLite WAL verification.
	if out, errOut, code = runCLI("act", "type", "@e_name", "Leo", "--wait", "ack"); code != 0 {
		t.Fatalf("act type failed: %s / %s", out, errOut)
	}
	actJSON, errOut, code := runCLI("--json", "act", "tap", "@e_submit", "--action-id", "submit-order-1", "--until", "visible:Submitted (1)", "--timeout", "3s")
	if code != 0 {
		t.Fatalf("act submit failed (code=%d): %s / %s", code, actJSON, errOut)
	}
	var actRes p.ActionResult
	if err := json.Unmarshal([]byte(actJSON), &actRes); err != nil {
		t.Fatalf("decode ActionResult: %v", err)
	}
	if actRes.Execution.Status != p.ExecApplied || actRes.Assertion.Status != p.AssertPassed {
		t.Fatalf("expected applied + passed, got: %+v", actRes)
	}

	// Replay the EXACT same non-idempotent action_id -> must deduplicate, NOT double-submit!
	dupJSON, errOut, code := runCLI("--json", "act", "tap", "@e_submit", "--action-id", "submit-order-1")
	if code != 0 {
		t.Fatalf("act dedup replay failed: %s / %s", dupJSON, errOut)
	}
	var dupRes p.ActionResult
	_ = json.Unmarshal([]byte(dupJSON), &dupRes)
	if !dupRes.Execution.Deduplicated {
		t.Fatalf("expected Deduplicated=true on replay, got %+v", dupRes.Execution)
	}

	// Verify SQLite WAL order count is strictly 1 (not 2!).
	sqlJSON, errOut, code := runCLI("--json", "state", "sql", "--db", "app.db", "SELECT COUNT(*) AS cnt FROM orders")
	if code != 0 {
		t.Fatalf("state sql failed: %s / %s", sqlJSON, errOut)
	}
	if !strings.Contains(sqlJSON, `"cnt":1`) && !strings.Contains(sqlJSON, `"cnt":"1"`) {
		t.Fatalf("expected exactly 1 order in SQLite WAL, got: %s", sqlJSON)
	}

	// 6. Virtual application clock & fixture verification.
	if out, errOut, code = runCLI("clock", "freeze", time.Now().UTC().Format(time.RFC3339)); code != 0 {
		t.Fatalf("clock freeze failed: %s / %s", out, errOut)
	}
	if out, errOut, code = runCLI("fixture", "apply", "subscribed_active"); code != 0 {
		t.Fatalf("fixture apply failed: %s / %s", out, errOut)
	}
	if out, errOut, code = runCLI("clock", "advance", "45s"); code != 0 {
		t.Fatalf("clock advance failed: %s / %s", out, errOut)
	}
	if out, errOut, code = runCLI("fixture", "verify", "subscribed_expired"); code != 0 {
		t.Fatalf("expected subscribed_expired after +45s virtual app clock advance: %s / %s", out, errOut)
	}

	// 7. Share experience link via clivm-relay + Zero-Idle-Encoding + Single-Writer Takeover Lock!
	shareOut, errOut, code := runCLI("--json", "share", "--mode", "interactive", "--relay", relaySrv.URL)
	if code != 0 {
		t.Fatalf("clivm share failed: %s / %s", shareOut, errOut)
	}
	var lease p.ShareLease
	if err := json.Unmarshal([]byte(shareOut), &lease); err != nil {
		t.Fatalf("decode ShareLease: %v\n%s", err, shareOut)
	}
	if lease.RelayShareURL == "" || lease.LANURL == "" {
		t.Fatalf("expected both LANURL and RelayShareURL, got: %+v", lease)
	}

	// SLO check: 0 connected viewers => 0 background frame encoding loops!
	if got := shareMgr.ActiveEncodingCount(); got != 0 {
		t.Fatalf("expected 0 active encoders when 0 viewers connected, got %d", got)
	}

	// External teammate opens RelayShareURL stream across clivm-relay.
	parsedRelayURL, err := url.Parse(lease.RelayShareURL)
	if err != nil {
		t.Fatalf("parse RelayShareURL: %v", err)
	}
	streamURL := fmt.Sprintf("%s://%s%s/stream?%s", parsedRelayURL.Scheme, parsedRelayURL.Host, parsedRelayURL.Path, parsedRelayURL.RawQuery)
	controlURL := fmt.Sprintf("%s://%s%s/control?%s", parsedRelayURL.Scheme, parsedRelayURL.Host, parsedRelayURL.Path, parsedRelayURL.RawQuery)

	viewerCtx, viewerCancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(viewerCtx, http.MethodGet, streamURL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect relay stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("relay stream HTTP %d: %s", resp.StatusCode, b)
	}

	// Parse SSE hello (extract viewer capability ID) and confirm live frame arrives!
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	var viewerID string
	var gotFrame bool
	readDeadline := time.After(5 * time.Second)
	lineCh := make(chan string, 32)
	go func() {
		defer close(lineCh)
		for scanner.Scan() {
			lineCh <- scanner.Text()
		}
	}()
	for viewerID == "" || !gotFrame {
		select {
		case <-readDeadline:
			t.Fatalf("timed out waiting for SSE hello/frame via clivm-relay (viewerID=%q gotFrame=%v)", viewerID, gotFrame)
		case line, ok := <-lineCh:
			if !ok {
				t.Fatalf("relay SSE stream closed unexpectedly")
			}
			if strings.HasPrefix(line, "data: ") && viewerID == "" && strings.Contains(line, `"viewer"`) {
				var hello struct {
					Viewer string `json:"viewer"`
				}
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &hello)
				viewerID = hello.Viewer
			} else if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"format":"png"`) {
				gotFrame = true
			}
		}
	}

	if shareMgr.ActiveEncodingCount() != 1 {
		t.Fatalf("expected 1 active encoder while viewer is watching, got %d", shareMgr.ActiveEncodingCount())
	}

	// Teammate clicks "Take Over" (HUMAN_CONTROL) through clivm-relay.
	takeReq, _ := http.NewRequest(http.MethodPost, controlURL, strings.NewReader(`{"target_owner":"HUMAN_CONTROL"}`))
	takeReq.Header.Set("Content-Type", "application/json")
	takeReq.Header.Set("X-Clivm-Viewer", viewerID)
	takeResp, err := http.DefaultClient.Do(takeReq)
	if err != nil || takeResp.StatusCode != http.StatusNoContent && takeResp.StatusCode != http.StatusOK {
		t.Fatalf("human takeover failed: err=%v resp=%v", err, takeResp)
	}
	_ = takeResp.Body.Close()

	// While teammate holds HUMAN_CONTROL, Agent action MUST pause cleanly (`paused_by_human`, exit 2).
	pausedJSON, _, pausedCode := runCLI("--json", "act", "tap", "@e_submit")
	if pausedCode == 0 {
		t.Fatalf("expected non-zero exit when paused by human, got 0: %s", pausedJSON)
	}
	var pausedRes p.ActionResult
	_ = json.Unmarshal([]byte(pausedJSON), &pausedRes)
	if pausedRes.Execution.Status != p.ExecPausedByHuman {
		t.Fatalf("expected ExecPausedByHuman, got %+v", pausedRes.Execution)
	}

	// Teammate closes browser tab -> auto-releases HUMAN_CONTROL -> RESYNC_UI -> 0 active encoders!
	viewerCancel()
	_ = resp.Body.Close()
	encStopDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(encStopDeadline) && shareMgr.ActiveEncodingCount() != 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := shareMgr.ActiveEncodingCount(); got != 0 {
		t.Fatalf("expected active encoders to return to 0 after viewer disconnect, got %d", got)
	}

	// After human takeover + release (RESYNC_UI), stale pre-takeover @ref handles are invalidated
	// until the Agent refreshes `clivm ui` (or uses a semantic selector).
	staleAfterHuman, _, staleCode := runCLI("--json", "act", "tap", "@e_submit")
	if staleCode == 0 || !strings.Contains(staleAfterHuman, `"stale_ref"`) {
		t.Fatalf("expected stale_ref on pre-human handle before UI resync read, got code=%d: %s", staleCode, staleAfterHuman)
	}
	if _, errOut, code = runCLI("ui"); code != 0 {
		t.Fatalf("clivm ui resync failed: %s", errOut)
	}
	resumedJSON, errOut, code := runCLI("--json", "act", "tap", "@e_submit", "--until", "visible:Submitted (2)", "--timeout", "3s")
	if code != 0 {
		t.Fatalf("expected agent to resume cleanly after UI resync: %s / %s", resumedJSON, errOut)
	}

	// 8. Reset increments epoch (1 -> 2) & clears orders; Down leaves 0 orphan sessions.
	resetJSON, errOut, code := runCLI("--json", "reset", "app-data")
	if code != 0 {
		t.Fatalf("reset failed: %s / %s", resetJSON, errOut)
	}
	var resetSess p.SessionInfo
	_ = json.Unmarshal([]byte(resetJSON), &resetSess)
	if resetSess.Identity.Epoch != 2 {
		t.Fatalf("expected Epoch=2 after reset, got %d", resetSess.Identity.Epoch)
	}

	if out, errOut, code = runCLI("down"); code != 0 {
		t.Fatalf("down failed: %s / %s", out, errOut)
	}
	psJSON, _, code := runCLI("--json", "ps")
	if code != 0 || strings.TrimSpace(psJSON) != "[]" {
		t.Fatalf("expected empty session list after down, got: %s", psJSON)
	}

	cancel()
	if dErr := <-daemonDone; dErr != nil {
		t.Fatalf("daemon clean shutdown error: %v", dErr)
	}
}

func TestEndToEndUnixnuMultiMacOS(t *testing.T) {
	const count = 4
	template := t.TempDir()
	for _, name := range []string{"edk2.fd", "boot.img", "systemos.img", "data-store.img"} {
		if err := os.WriteFile(filepath.Join(template, name), []byte(name), 0400); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("CLIVM_UNIXNU_TEMPLATE_DIR", template)
	t.Setenv("CLIVM_UNIXNU_BACKEND", "qemu-kvm")
	t.Setenv("CLIVM_UNIXNU_CPUS", "4")
	t.Setenv("CLIVM_UNIXNU_MEMORY_MIB", "4096")
	t.Setenv("CLIVM_UNIXNU_KSM", "1")
	cfg := unixnuConfigFromEnv()
	if cfg.Backend != unixnu.BackendQEMUKVM || cfg.CPUs != 4 || cfg.MemoryMiB != 4096 || !cfg.EnableKSM {
		t.Fatalf("unexpected UniXNU config: %+v", cfg)
	}
	starter := &mockUnixnuStarter{template: template}
	disks := &unixnuDisks{Driver: storage.NewDriver()}
	cfg.Starter, cfg.Storage = starter, disks
	reg := buildRegistry(nil, cfg)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, reg, []net.Listener{ln}) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("daemon shutdown: %v", err)
		}
	}()
	t.Setenv(p.EnvSocketPath, "")
	t.Setenv(p.EnvDaemonURL, "http://"+ln.Addr().String())
	c := client.New()

	// Start all requests together and check one live snapshot before any Down.
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range count {
		wg.Go(func() {
			<-start
			appID := fmt.Sprintf("dev.clivm.guest%d", i)
			_, err := c.Up(ctx, p.UpRequest{
				Target: p.TargetMacOS, Provider: "unixnu-virt", AppID: appID, ArtifactPath: appID + ".app",
			})
			if err != nil {
				t.Errorf("up %s: %v", appID, err)
			}
		})
	}
	close(start)
	wg.Wait()
	live, err := c.Sessions(ctx)
	if err != nil || len(live) != count {
		t.Fatalf("expected %d simultaneous sessions, got %d: %v", count, len(live), err)
	}
	for _, sess := range live {
		if sess.Phase != p.PhaseLeased || sess.Provider != "unixnu-virt" || sess.Target != p.TargetMacOS || sess.ClockSkewMS != -42 {
			t.Fatalf("unexpected lease: %+v", sess)
		}
		sid := sess.Identity.SessionID
		ui, err := c.UI(ctx, sid, p.UIQuery{})
		if err != nil || len(ui.Nodes) != 1 || ui.Nodes[0].Value != "data-store.img" {
			t.Fatalf("initial UI for %s: %+v, %v", sid, ui, err)
		}
		// Reuse the same action ID in each session to exercise per-lease isolation.
		res, err := c.Act(ctx, sid, p.ActionRequest{
			ActionID: "write", Kind: p.ActionType, Target: p.Selector{Name: "Message"},
			Text: sid, Wait: p.WaitSpec{Mode: p.WaitAck},
		})
		if err != nil || res.Execution.Status != p.ExecApplied || res.Execution.Deduplicated {
			t.Fatalf("act %s: %+v, %v", sid, res.Execution, err)
		}
	}

	// Read back after all writes. The separate App Bridge port identifies the
	// attached disk, so the UI, bridge, and on-disk contents must all agree.
	seen := make(map[string]bool)
	for _, sess := range live {
		sid := sess.Identity.SessionID
		ui, err := c.UI(ctx, sid, p.UIQuery{})
		if err != nil || len(ui.Nodes) != 1 || ui.Nodes[0].Value != sid {
			t.Fatalf("isolated UI for %s: %+v, %v", sid, ui, err)
		}
		caps, err := c.Capabilities(ctx, sid)
		path := caps.Capabilities["mock.data"].Source
		if err != nil || path == "" || seen[path] {
			t.Fatalf("missing or shared app bridge for %s: %q, %v", sid, path, err)
		}
		seen[path] = true
		value, err := os.ReadFile(path)
		if err != nil || string(value) != sid {
			t.Fatalf("data disk %s: got %q, want %q, err=%v", path, value, sid, err)
		}
		entry, ok := disks.data.Load(path)
		if !ok {
			t.Fatalf("disk was not cloned: %s", path)
		}
		report := entry.(storage.CloneReport)
		if report.SourcePath != filepath.Join(template, "data-store.img") || disks.SupportsCoW(template) && report.Method != storage.MethodAPFSClone {
			t.Fatalf("unexpected data clone: %+v", report)
		}
		t.Logf("session %s leased with %s", sid, report.Method)
	}
	for _, name := range []string{"systemos.img", "data-store.img"} {
		if data, err := os.ReadFile(filepath.Join(template, name)); err != nil || string(data) != name {
			t.Fatalf("template %s changed: %q, %v", name, data, err)
		}
	}

	for _, sess := range live {
		if _, err := c.Down(ctx, sess.Identity.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	if remaining, err := c.Sessions(ctx); err != nil || len(remaining) != 0 {
		t.Fatalf("sessions after teardown: %+v, %v", remaining, err)
	}
	starter.mu.Lock()
	defer starter.mu.Unlock()
	if len(starter.guests) != count {
		t.Fatalf("started %d guests, want %d", len(starter.guests), count)
	}
	for _, guest := range starter.guests {
		select {
		case <-guest.Done():
		default:
			t.Errorf("guest still running: %s", guest.dir)
		}
		if _, err := os.Stat(guest.dir); !os.IsNotExist(err) {
			t.Errorf("guest directory not removed: %s, %v", guest.dir, err)
		}
	}
}
