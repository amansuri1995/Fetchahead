package policy

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultIsSafe(t *testing.T) {
	p := Default()
	if p.Mode != ModeShadow {
		t.Fatal("default mode must be shadow")
	}
	if len(p.Tools) != 0 || p.TrustAnnotations {
		t.Fatal("default must approve no tools")
	}
	if p.FollowLists != 0 {
		t.Fatal("list following must be off by default: it makes calls outside the budget")
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.json")
	os.WriteFile(path, []byte(`{"mode":"accelerate","threshold":0.4,"ttl":"10s","tools":{"get_order":{"ttl":"5s"},"get_user":{},"search":{"early":false}}}`), 0o600)
	p, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != ModeAccelerate || p.Threshold != 0.4 || p.MaxPerStep != 2 {
		t.Fatalf("bad load: %+v", p)
	}
	if p.TTLFor("get_order") != 5*time.Second || p.TTLFor("get_user") != 10*time.Second {
		t.Fatal("ttl")
	}
	if !p.Listed("get_user") || p.Listed("delete_user") {
		t.Fatal("listing")
	}
	if !p.Listed("search") || p.Approved("search") || !p.Approved("get_user") {
		t.Fatal("early:false lists a read-only tool without approving early calls")
	}
}

func TestLoadRejects(t *testing.T) {
	dir := t.TempDir()
	for i, body := range []string{
		`{"mode":"fast"}`,
		`{"threshold":2}`,
		`{"unknown_field":1}`,
		`{"ttl":"-1s"}`,
		`{"verify_rate":1.5}`,
		`{"follow_lists":-1}`,
		`{"follow_lists":11}`,
		`not json`,
	} {
		path := filepath.Join(dir, "p.json")
		os.WriteFile(path, []byte(body), 0o600)
		if _, err := Load(path); err == nil {
			t.Fatalf("case %d (%s) should fail", i, body)
		}
	}
}

func TestAddTools(t *testing.T) {
	p := Default()
	p.AddTools(" a, b ,,c")
	if got := p.ToolNames(); len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("got %v", got)
	}
}

func TestDurationNumber(t *testing.T) {
	var d Duration
	if err := d.UnmarshalJSON([]byte(`2.5`)); err != nil || time.Duration(d) != 2500*time.Millisecond {
		t.Fatalf("got %v %v", d, err)
	}
}
