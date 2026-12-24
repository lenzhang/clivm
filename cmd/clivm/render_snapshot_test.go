package main

import (
	"strings"
	"testing"

	p "clivm/internal/protocol"
)

func TestSnapshotLineMemory(t *testing.T) {
	s := p.SnapshotInfo{Name: "warm", Target: p.TargetIOS, Provider: "vphone", SizeBytes: 131}
	if line := snapshotLine(s); strings.Contains(line, "memory=") {
		t.Fatal(line)
	}
	s.MemoryBytes = 6_083_000_000
	if line := snapshotLine(s); !strings.Contains(line, "131 bytes ") || !strings.Contains(line, " memory=6.1GB") {
		t.Fatal(line)
	}
}
