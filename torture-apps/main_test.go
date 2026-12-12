package main

import (
	p "clivm/internal/protocol"
	"testing"
)

func TestHeadlessScenario(t *testing.T) {
	result, err := run(t.Context())
	if err != nil || result.Settle.Status != "settled" || result.Assertion.Status != p.AssertPassed || result.Execution.Status != p.ExecApplied {
		t.Fatal(result, err)
	}
}
