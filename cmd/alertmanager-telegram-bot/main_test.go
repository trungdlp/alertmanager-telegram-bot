package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionFlag(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-version"}, &out, &out); err != nil || !strings.Contains(out.String(), "alertmanager-telegram-bot") {
		t.Fatalf("%v %s", err, out.String())
	}
}

func TestCheckConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(cfg, []byte(`
telegram: {token: "1:x"}
templates: {dir: "`+filepath.Join("..", "..", "examples", "templates")+`"}
alertmanagers: [{name: a, url: "http://am:9093", default_destinations: [d]}]
destinations: [{name: d, chat_id: -1, template: team}]
rbac: {users: {"1": admin}}
`), 0o600)
	var out bytes.Buffer
	if err := run([]string{"-check-config", "-config", cfg}, &out, &out); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	if !strings.Contains(out.String(), "configuration OK") {
		t.Fatal(out.String())
	}
	bad := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(bad, []byte(`
telegram: {token: "1:x"}
alertmanagers: [{name: a, url: "http://am:9093", default_destinations: [d]}]
destinations: [{name: d, chat_id: -1, template: missing}]
rbac: {users: {"1": admin}}
`), 0o600)
	if err := run([]string{"-check-config", "-config", bad}, &out, &out); err == nil || !strings.Contains(err.Error(), "template set") {
		t.Fatalf("expected template error, got %v", err)
	}
}
