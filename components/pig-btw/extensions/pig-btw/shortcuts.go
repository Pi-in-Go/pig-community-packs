package pigbtw

import "strings"

// BtwShortcutAction names one remappable BTW overlay toggle.
type BtwShortcutAction string

const (
	BtwShortcutFocus  BtwShortcutAction = "focus"
	BtwShortcutWidth  BtwShortcutAction = "width"
	BtwShortcutHeight BtwShortcutAction = "height"
)

// BtwShortcutBindings holds the resolved key lists for each toggle.
type BtwShortcutBindings struct {
	Focus  []string
	Width  []string
	Height []string
}

type btwShortcutToggleSpec struct {
	action   BtwShortcutAction
	envName  string
	defaults []string
	label    string
}

// Toggles are in conflict-priority order: a later toggle drops a key an
// earlier one already owns.
var btwShortcutToggles = []btwShortcutToggleSpec{
	{BtwShortcutFocus, "PI_BTW_FOCUS_KEYS", []string{"alt+/", "super+/", "ctrl+alt+w"}, "focus"},
	{BtwShortcutWidth, "PI_BTW_WIDTH_KEYS", []string{"alt+w"}, "width"},
	{BtwShortcutHeight, "PI_BTW_HEIGHT_KEYS", []string{"alt+h"}, "height"},
}

var (
	btwShortcutModifiers   = map[string]bool{"ctrl": true, "shift": true, "alt": true, "super": true}
	btwShortcutModifierSeq = []string{"ctrl", "shift", "alt", "super"}
	btwShortcutFunctionSet = map[string]bool{
		"f1": true, "f2": true, "f3": true, "f4": true, "f5": true, "f6": true,
		"f7": true, "f8": true, "f9": true, "f10": true, "f11": true, "f12": true,
	}
	btwShortcutAliases = map[string]string{"esc": "escape", "return": "enter"}
	btwShortcutSymbols = map[string]bool{
		"`": true, "-": true, "=": true, "[": true, "]": true, "\\": true,
		";": true, "'": true, ",": true, ".": true, "/": true, "!": true,
		"@": true, "#": true, "$": true, "%": true, "^": true, "&": true,
		"*": true, "(": true, ")": true, "_": true, "+": true, "|": true,
		"~": true, "{": true, "}": true, ":": true, "<": true, ">": true,
		"?": true,
	}
	btwShortcutSpecialKeys = map[string]bool{
		"escape": true, "esc": true, "enter": true, "return": true, "tab": true,
		"space": true, "backspace": true, "delete": true, "insert": true,
		"clear": true, "home": true, "end": true, "pageup": true, "pagedown": true,
		"up": true, "down": true, "left": true, "right": true,
		"f1": true, "f2": true, "f3": true, "f4": true, "f5": true, "f6": true,
		"f7": true, "f8": true, "f9": true, "f10": true, "f11": true, "f12": true,
	}
)

// ResolveBtwShortcutBindings resolves PI_BTW_FOCUS_KEYS, PI_BTW_WIDTH_KEYS,
// and PI_BTW_HEIGHT_KEYS. Unset variables use their defaults; any configured
// value is taken literally, so a list with nothing bindable disables the
// toggle instead of restoring the defaults. Warnings are reported through warn
// when non-nil.
func ResolveBtwShortcutBindings(env map[string]string, warn func(string)) BtwShortcutBindings {
	bindings := BtwShortcutBindings{Focus: []string{}, Width: []string{}, Height: []string{}}
	claimed := map[string]BtwShortcutAction{}
	report := func(message string) {
		if warn != nil {
			warn(message)
		}
	}

	for index, spec := range btwShortcutToggles {
		raw, set := env[spec.envName]
		configured := resolveBtwShortcuts(raw, set, spec.envName, spec.defaults, report)
		conflicts := map[BtwShortcutAction][]string{}
		keys := make([]string, 0, len(configured))
		for _, key := range configured {
			owner, owned := claimed[canonicalShortcutKey(key)]
			if !owned {
				keys = append(keys, key)
				continue
			}
			conflicts[owner] = append(conflicts[owner], key)
		}
		for _, owner := range btwShortcutToggles[:index] {
			if lost := conflicts[owner.action]; len(lost) > 0 {
				report("pi-btw: " + spec.envName + ": " + string(owner.action) + " wins conflicting " + strings.Join(lost, ", ") + ".")
			}
		}
		if len(configured) > 0 && len(keys) == 0 {
			report("pi-btw: " + spec.envName + " has no usable entries; the toggle is disabled.")
		}
		for _, key := range keys {
			claimed[canonicalShortcutKey(key)] = spec.action
		}
		switch spec.action {
		case BtwShortcutFocus:
			bindings.Focus = keys
		case BtwShortcutWidth:
			bindings.Width = keys
		case BtwShortcutHeight:
			bindings.Height = keys
		}
	}
	return bindings
}

func resolveBtwShortcuts(raw string, set bool, name string, defaults []string, warn func(string)) []string {
	if !set {
		return append([]string(nil), defaults...)
	}
	entries := strings.Split(raw, ",")
	for i := range entries {
		entries[i] = strings.ToLower(strings.TrimSpace(entries[i]))
	}
	anyNonEmpty := false
	for _, entry := range entries {
		if entry != "" {
			anyNonEmpty = true
			break
		}
	}
	if !anyNonEmpty {
		warn("pi-btw: " + name + " has no usable entries; the toggle is disabled.")
		return []string{}
	}

	seen := map[string]bool{}
	shortcuts := []string{}
	var refused []string
	rejected := false
	for _, entry := range entries {
		if entry == "" {
			rejected = true
			continue
		}
		if IsReservedShortcut(entry) {
			refused = append(refused, entry)
			continue
		}
		canonical := ""
		if IsValidShortcut(entry) {
			canonical = canonicalShortcutKey(entry)
		}
		if canonical == "" || seen[canonical] {
			rejected = true
			continue
		}
		seen[canonical] = true
		shortcuts = append(shortcuts, entry)
	}
	if rejected {
		warn("pi-btw: " + name + ": ignored empty, duplicate, or invalid entries.")
	}
	if len(refused) > 0 {
		warn("pi-btw: " + name + ": skipped " + strings.Join(refused, ", ") + "; a base key needs ctrl, alt, or super unless it is an F-key, and shift alone does not count.")
	}
	if len(shortcuts) == 0 {
		warn("pi-btw: " + name + " has no usable entries; the toggle is disabled.")
		return []string{}
	}
	return shortcuts
}

// IsValidShortcut validates a candidate against the pi-tui KeyId grammar.
func IsValidShortcut(candidate string) bool {
	segments := strings.Split(candidate, "+")
	base := segments[len(segments)-1]
	segments = segments[:len(segments)-1]
	if !isValidShortcutBaseKey(base) {
		return false
	}
	if len(segments) > 0 && (base == "esc" || base == "escape") {
		return false
	}
	seen := map[string]bool{}
	for _, segment := range segments {
		if !btwShortcutModifiers[segment] || seen[segment] {
			return false
		}
		seen[segment] = true
	}
	return true
}

// IsReservedShortcut reports whether a bare key (or shift-only key) would
// shadow text input or a key the overlay needs itself.
func IsReservedShortcut(candidate string) bool {
	if !IsValidShortcut(candidate) {
		return false
	}
	segments := strings.Split(candidate, "+")
	base := segments[len(segments)-1]
	segments = segments[:len(segments)-1]
	for _, segment := range segments {
		if segment != "shift" {
			return false
		}
	}
	return !btwShortcutFunctionSet[base]
}

func isValidShortcutBaseKey(base string) bool {
	if len(base) == 1 {
		ch := base[0]
		return (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || btwShortcutSymbols[base]
	}
	return btwShortcutSpecialKeys[base]
}

func canonicalShortcutKey(entry string) string {
	segments := strings.Split(entry, "+")
	base := segments[len(segments)-1]
	segments = segments[:len(segments)-1]
	modifiers := make([]string, 0, len(segments))
	for _, modifier := range btwShortcutModifierSeq {
		for _, segment := range segments {
			if segment == modifier {
				modifiers = append(modifiers, modifier)
				break
			}
		}
	}
	if alias, ok := btwShortcutAliases[base]; ok {
		base = alias
	}
	modifiers = append(modifiers, base)
	return strings.Join(modifiers, "+")
}

// FormatShortcutLabel capitalizes modifiers for display.
func FormatShortcutLabel(shortcut string) string {
	segments := strings.Split(shortcut, "+")
	for i, segment := range segments {
		switch segment {
		case "ctrl":
			segments[i] = "Ctrl"
		case "alt":
			segments[i] = "Alt"
		case "shift":
			segments[i] = "Shift"
		case "super":
			segments[i] = "Super"
		}
	}
	return strings.Join(segments, "+")
}

// GetBtwPrimaryShortcutLabel returns the first configured key for action.
func GetBtwPrimaryShortcutLabel(action BtwShortcutAction, bindings BtwShortcutBindings) string {
	keys := shortcutKeysForAction(action, bindings)
	if len(keys) == 0 {
		return ""
	}
	return FormatShortcutLabel(keys[0])
}

func shortcutKeysForAction(action BtwShortcutAction, bindings BtwShortcutBindings) []string {
	switch action {
	case BtwShortcutFocus:
		return bindings.Focus
	case BtwShortcutWidth:
		return bindings.Width
	case BtwShortcutHeight:
		return bindings.Height
	}
	return nil
}

// GetBtwShortcutToggleHint returns "<key> <text>", or blank when the toggle has
// no key left to name.
func GetBtwShortcutToggleHint(action BtwShortcutAction, text string, bindings BtwShortcutBindings) string {
	label := GetBtwPrimaryShortcutLabel(action, bindings)
	if label == "" {
		return ""
	}
	return label + " " + text
}

// BuildBtwShortcutHint renders the overlay hint line.
func BuildBtwShortcutHint(bindings BtwShortcutBindings) string {
	parts := []string{"Esc", "↑↓ scroll"}
	for _, spec := range btwShortcutToggles {
		if hint := GetBtwShortcutToggleHint(spec.action, spec.label, bindings); hint != "" {
			parts = append(parts, hint)
		}
	}
	return strings.Join(parts, " · ")
}
