package main

import (
	"os"
	"strings"
	"testing"

	"clivm/internal/client"
)

// Keep the copyable stdin example in sync with the daemon's batch schema.
func TestSkillBatch(t *testing.T) {
	data, err := os.ReadFile("../../skills/clivm/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, ok := strings.Cut(string(data), "clivm do - <<'YAML'\n")
	if !ok {
		t.Fatal("missing batch example")
	}
	body, _, ok := strings.Cut(example, "\nYAML\n")
	if !ok {
		t.Fatal("unterminated batch example")
	}
	batch, err := client.ParseBatch([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Steps) != 2 || !batch.FailFast || batch.Steps[0].Action == nil || batch.Steps[0].Action.Target.Name != "Save" || batch.Steps[1].Expect == nil || batch.Steps[1].Expect.TimeoutMS != 3000 {
		t.Fatalf("unexpected batch %#v", batch)
	}
}
