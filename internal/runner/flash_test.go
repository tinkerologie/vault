package runner

import (
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
)

func TestForwardFlashSettings(t *testing.T) {
	dst := map[string]any{}
	opts, ok := forwardFlashSettings(dst, "folder", map[string]any{"path": "/boot", "preset": "flash"})
	if !ok || opts.Scope != flash.ScopeFull || opts.IncludeLogs {
		t.Fatalf("legacy flash item = %+v %v, want full without logs", opts, ok)
	}
	if dst["flash_scope"] != "full" || dst["include_logs"] != false {
		t.Errorf("engine settings = %v", dst)
	}

	dst = map[string]any{}
	opts, ok = forwardFlashSettings(dst, "folder", map[string]any{"preset": "flash", "flash_scope": "config", "include_logs": true})
	if !ok || opts.Scope != flash.ScopeConfig || !opts.IncludeLogs || dst["flash_scope"] != "config" {
		t.Fatalf("config item = %+v %v %v", opts, ok, dst)
	}

	dst = map[string]any{}
	if _, ok := forwardFlashSettings(dst, "folder", map[string]any{"path": "/boot"}); ok || len(dst) != 0 {
		t.Errorf("custom /boot folder must not be treated as flash: %v", dst)
	}
	if _, ok := forwardFlashSettings(dst, "container", map[string]any{"preset": "flash"}); ok {
		t.Error("container treated as flash")
	}
}

func TestFlashScopeChanged(t *testing.T) {
	item := db.JobItem{ItemName: "Flash Drive", ItemType: "folder", Settings: `{"path":"/boot","preset":"flash","flash_scope":"config"}`}
	legacy := &db.RestorePoint{Metadata: `{"item_types":{"Flash Drive":"folder"},"item_sizes":{"Flash Drive":10}}`}
	recordedConfig := &db.RestorePoint{Metadata: `{"flash_items":{"Flash Drive":{"flash_scope":"config","include_logs":false}}}`}

	if !flashScopeChanged(legacy, item, flash.Options{Scope: flash.ScopeConfig}) {
		t.Error("legacy full parent → config scope must force a full capture")
	}
	if flashScopeChanged(legacy, item, flash.Options{Scope: flash.ScopeFull}) {
		t.Error("legacy full parent → full scope can chain")
	}
	if flashScopeChanged(recordedConfig, item, flash.Options{Scope: flash.ScopeConfig}) {
		t.Error("same recorded scope can chain")
	}
	if !flashScopeChanged(recordedConfig, item, flash.Options{Scope: flash.ScopeFull}) {
		t.Error("recorded config parent → full must force a full capture")
	}
	if flashScopeChanged(nil, item, flash.Options{Scope: flash.ScopeFull}) {
		t.Error("no parent cannot have changed")
	}
}

func TestFlashItemsMeta(t *testing.T) {
	runs := map[string]flash.Options{
		"Flash Drive": {Scope: flash.ScopeFull},
		"Failed":      {Scope: flash.ScopeConfig},
	}
	got := flashItemsMeta(runs, map[string]string{"Flash Drive": "folder", "appdata": "folder"})
	if len(got) != 1 || got["Flash Drive"].Scope != flash.ScopeFull {
		t.Fatalf("flashItemsMeta = %v, want only the successful flash item", got)
	}
	if len(flashItemsMeta(nil, nil)) != 0 {
		t.Error("empty run must record nothing")
	}
}
