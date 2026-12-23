package format

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	p "clivm/internal/protocol"
)

func TestUI(t *testing.T) {
	n := p.UINode{Ref: "@e1", Role: "button", Name: "Save", Focused: true}
	s := p.UISnapshot{Revision: 8, TotalNodes: 5, ReturnedNodes: 1, Truncated: true, SystemModal: &p.SystemModal{Status: p.OverlayBlockingInteractable, Title: "Allow?"}, Nodes: []p.UINode{n}}
	got := UI(s)
	if !strings.HasPrefix(got, "[BLOCKING_INTERACTABLE \"Allow?\"]") || !strings.Contains(got, "UI rev=8 nodes=1/5 truncated=true") || !strings.Contains(got, `@e1 button "Save" [disabled] [focused]`) {
		t.Fatal(got)
	}
	s.Truncated = false
	for range 100 {
		n.Name = strings.Repeat("界", 500)
		s.Nodes = append(s.Nodes, n)
	}
	if got = UI(s); len(got) > 499 || !utf8.ValidString(got) || !strings.Contains(got, "truncated=true") {
		t.Fatal(got)
	}
	checkJSON(t, s)
}
func checkJSON(t *testing.T, v any) {
	t.Helper()
	want, _ := json.Marshal(v)
	if s, err := Render(v, true); err != nil || s != string(want) {
		t.Fatal("JSON changed", err)
	}
}
func TestAction(t *testing.T) {
	r := p.ActionResult{Identity: p.IdentityTuple{ActionID: "x"}, Execution: p.ExecutionReport{Status: p.ExecApplied}, Assertion: p.AssertionReport{Status: p.AssertInconclusive}, Observation: p.ObservationReport{Coverage: map[string]string{"ui": "full", "db": "ro"}, UIDiff: []string{"Saved"}, Events: []p.ObservedEvent{{Category: "network", Attribution: "direct", Summary: "200"}, {Category: "state", Summary: "ok"}, {Category: "crash", Summary: "boom"}}}}
	s := Action(r)
	for _, part := range []string{"ACTION x", "RESULT applied", "SETTLE", "ASSERT inconclusive", "UI Saved", "NETWORK direct 200", "STATE ok", "ERRORS boom", "COVERAGE", "db=ro ui=full"} {
		if !strings.Contains(s, part) {
			t.Fatalf("missing %q in %q", part, s)
		}
	}
	r.Observation.UIDiff = []string{strings.Repeat("文", 1000)}
	r.EvidenceRefs = r.Observation.UIDiff
	r.Execution.Error = r.Observation.UIDiff[0]
	r.Assertion.Reason = r.Execution.Error
	r.UpdatedSubtree = &p.UISnapshot{SystemModal: &p.SystemModal{Status: p.OverlayBlockingInaccessible, Message: r.Execution.Error}}
	if got := Action(r); len(got) > 499 || !utf8.ValidString(got) || !strings.HasPrefix(got, "[BLOCKING_INACCESSIBLE") {
		t.Fatal(got)
	}
	checkJSON(t, r)
}

func TestEvidenceSummaries(t *testing.T) {
	long := strings.Repeat("测试", 500)
	for _, v := range []any{
		p.ScreenshotResponse{Data: []byte(long), Marks: []p.ScreenshotMark{{Index: 1, Name: long}}},
		p.RecordStartResponse{FPS: 15}, p.RecordStopResponse{MP4Path: long},
		p.NetStatusResponse{CassettePath: long}, p.NetTracesResponse{Traces: []p.NetTrace{{URL: long}}},
		p.ShareReproResponse{YAML: long, Steps: 2}, p.WarmSnapshotResponse{Name: long},
	} {
		s, err := Render(v, false)
		if err != nil || s == "" || len(s) > 499 || !utf8.ValidString(s) || strings.HasPrefix(s, "{") {
			t.Errorf("%T: %s %v", v, s, err)
		}
		checkJSON(t, v)
	}
}

func TestSessionStart(t *testing.T) {
	s := p.SessionInfo{Start: p.StartContinued, Snapshot: "ready"}
	if got, err := Render(s, false); err != nil || !strings.Contains(got, " start=continued snapshot=ready ") || strings.Contains(got, "START_NOTE") {
		t.Fatal(got, err)
	}
	s.Start, s.StartNote = p.StartBooted, "the template\nhas changed"
	if got, err := Render(s, false); err != nil || !strings.Contains(got, " start=booted ") || !strings.Contains(got, "\nSTART_NOTE=the template has changed") {
		t.Fatal(got, err)
	}
}

func TestEmptySessionTable(t *testing.T) {
	s := p.SessionInfo{Identity: p.IdentityTuple{SessionID: "sample"}, Target: p.TargetHarmonyOS, Provider: "torture", Phase: p.PhaseLeased, AppStatus: p.AppStatusNone, WorkspaceDir: "project"}
	got := SessionTable([]p.SessionInfo{s})
	lines := strings.Split(got, "\n")
	if len(lines) != 2 || strings.Join(strings.Fields(lines[0]), " ") != "SESSION TARGET PROVIDER PHASE APP_STATUS APP ARTIFACT WORKSPACE EXPIRES NAME" || strings.Join(strings.Fields(lines[1]), " ") != "sample harmonyos torture LEASED none - - project - -" {
		t.Fatal(got)
	}
}
