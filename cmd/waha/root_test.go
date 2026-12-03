package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestVersionText(t *testing.T) {
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "waha ") {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func TestVersionJSON(t *testing.T) {
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", out.String(), err)
	}
	for _, k := range []string{"version", "go_version", "platform"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing key %q in %v", k, got)
		}
	}
}

func TestRootHelpHasHonestFraming(t *testing.T) {
	cmd := newRootCmd()
	if !strings.Contains(cmd.Short, "redundancy and encryption") {
		t.Fatalf("root help should describe the tool as storage pooling with redundancy and encryption, got %q", cmd.Short)
	}
}
