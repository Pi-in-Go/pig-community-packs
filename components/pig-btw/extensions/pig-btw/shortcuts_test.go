package pigbtw

import (
	"reflect"
	"strings"
	"testing"
)

func TestResolveBtwShortcutBindingsDefaultsAndValidation(t *testing.T) {
	warnings := []string{}
	got := ResolveBtwShortcutBindings(map[string]string{}, func(msg string) { warnings = append(warnings, msg) })
	want := BtwShortcutBindings{
		Focus:  []string{"alt+/", "super+/", "ctrl+alt+w"},
		Width:  []string{"alt+w"},
		Height: []string{"alt+h"},
	}
	if !reflect.DeepEqual(got, want) || len(warnings) != 0 {
		t.Fatalf("unexpected defaults: %+v warnings=%v", got, warnings)
	}

	if !IsValidShortcut("ctrl+/") || !IsValidShortcut("super+enter") || !IsValidShortcut("f5") || !IsValidShortcut("a") {
		t.Fatalf("expected valid shortcuts")
	}
	for _, bad := range []string{"cmd+/", "control+x", "ctrl+ctrl+/", "ctrl+", "", "alt+escape", "shift+esc", "ctrl+alt+escape"} {
		if IsValidShortcut(bad) {
			t.Fatalf("expected %q to be invalid", bad)
		}
	}
	for _, reserved := range []string{"h", "shift+h", "space", "escape", "enter", "tab", "up", "shift+tab"} {
		if !IsReservedShortcut(reserved) {
			t.Fatalf("expected %q to be reserved", reserved)
		}
	}
	for _, allowed := range []string{"cmd+/", "f5", "ctrl+h", "alt+enter", "super+space", "shift+ctrl+/"} {
		if IsReservedShortcut(allowed) {
			t.Fatalf("expected %q not to be reserved", allowed)
		}
	}
}

func TestResolveBtwShortcutBindingsEmptyListsDisableToggles(t *testing.T) {
	warnings := []string{}
	got := ResolveBtwShortcutBindings(map[string]string{
		"PI_BTW_FOCUS_KEYS":  " ",
		"PI_BTW_WIDTH_KEYS":  ", ,",
		"PI_BTW_HEIGHT_KEYS": " , ",
	}, func(msg string) { warnings = append(warnings, msg) })
	if len(got.Focus) != 0 || len(got.Width) != 0 || len(got.Height) != 0 {
		t.Fatalf("expected all toggles disabled: %+v", got)
	}
	if hint := BuildBtwShortcutHint(got); hint != "Esc · ↑↓ scroll" {
		t.Fatalf("unexpected hint: %q", hint)
	}
	if len(warnings) != 3 {
		t.Fatalf("expected 3 warnings, got %v", warnings)
	}
}

func TestResolveBtwShortcutBindingsNormalizationAndConflicts(t *testing.T) {
	warnings := []string{}
	got := ResolveBtwShortcutBindings(map[string]string{
		"PI_BTW_FOCUS_KEYS": "Ctrl+/, ctrl+alt+b, CTRL+/, ,bogus+++",
		"PI_BTW_WIDTH_KEYS": "ctrl+alt+x,Ctrl+Alt+X,ctrl+alt+y",
	}, func(msg string) { warnings = append(warnings, msg) })
	want := BtwShortcutBindings{
		Focus:  []string{"ctrl+/", "ctrl+alt+b"},
		Width:  []string{"ctrl+alt+x", "ctrl+alt+y"},
		Height: []string{"alt+h"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected bindings: %+v", got)
	}
	if len(warnings) != 2 ||
		warnings[0] != "pi-btw: PI_BTW_FOCUS_KEYS: ignored empty, duplicate, or invalid entries." ||
		warnings[1] != "pi-btw: PI_BTW_WIDTH_KEYS: ignored empty, duplicate, or invalid entries." {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	warnings = nil
	got = ResolveBtwShortcutBindings(map[string]string{
		"PI_BTW_FOCUS_KEYS": "alt+w,ctrl+/",
		"PI_BTW_WIDTH_KEYS": "ctrl+/,ctrl+b",
	}, func(msg string) { warnings = append(warnings, msg) })
	want = BtwShortcutBindings{Focus: []string{"alt+w", "ctrl+/"}, Width: []string{"ctrl+b"}, Height: []string{"alt+h"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected conflict resolution: %+v", got)
	}
	found := false
	for _, warning := range warnings {
		if warning == "pi-btw: PI_BTW_WIDTH_KEYS: focus wins conflicting ctrl+/." {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected conflict warning, got %v", warnings)
	}

	// Canonical spelling unifies modifier order and default-key aliases while
	// the survivor keeps the order typed.
	warnings = nil
	got = ResolveBtwShortcutBindings(map[string]string{
		"PI_BTW_FOCUS_KEYS": "alt+ctrl+w,ctrl+return",
		"PI_BTW_WIDTH_KEYS": "ctrl+alt+w,ctrl+enter,alt+x",
	}, func(msg string) { warnings = append(warnings, msg) })
	want = BtwShortcutBindings{Focus: []string{"alt+ctrl+w", "ctrl+return"}, Width: []string{"alt+x"}, Height: []string{"alt+h"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected canonical resolution: %+v", got)
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "pi-btw: PI_BTW_WIDTH_KEYS: focus wins conflicting ctrl+alt+w, ctrl+enter.") {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
}

func TestResolveBtwShortcutBindingsRefusalsAndHint(t *testing.T) {
	warnings := []string{}
	got := ResolveBtwShortcutBindings(map[string]string{"PI_BTW_WIDTH_KEYS": "escape"}, func(msg string) { warnings = append(warnings, msg) })
	want := BtwShortcutBindings{
		Focus:  []string{"alt+/", "super+/", "ctrl+alt+w"},
		Width:  []string{},
		Height: []string{"alt+h"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected bindings: %+v", got)
	}
	if len(warnings) != 2 ||
		warnings[0] != "pi-btw: PI_BTW_WIDTH_KEYS: skipped escape; a base key needs ctrl, alt, or super unless it is an F-key, and shift alone does not count." ||
		warnings[1] != "pi-btw: PI_BTW_WIDTH_KEYS has no usable entries; the toggle is disabled." {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	warnings = nil
	got = ResolveBtwShortcutBindings(map[string]string{
		"PI_BTW_FOCUS_KEYS": "super+/,ctrl+/",
		"PI_BTW_WIDTH_KEYS": "",
	}, func(msg string) { warnings = append(warnings, msg) })
	if label := GetBtwPrimaryShortcutLabel(BtwShortcutFocus, got); label != "Super+/" {
		t.Fatalf("unexpected focus label: %q", label)
	}
	if hint := BuildBtwShortcutHint(got); hint != "Esc · ↑↓ scroll · Super+/ focus · Alt+h height" {
		t.Fatalf("unexpected hint: %q", hint)
	}
	if hint := GetBtwShortcutToggleHint(BtwShortcutWidth, "width", got); hint != "" {
		t.Fatalf("expected blank width hint, got %q", hint)
	}
}
