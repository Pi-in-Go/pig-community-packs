package frontend

import (
	"encoding/json"
	"strings"
	"testing"

	fe "github.com/Pi-in-Go/PiG/extensions/sdk/frontend"
	"github.com/stencil-hq/tern-sdk/go/tern"
)

func TestOpenDeclinesOutsideTern(t *testing.T) {
	sess, err := Frontend().Open(fe.Env{
		Getenv: func(k string) string {
			if k == "TERM_PROGRAM" {
				return "xterm-256color"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	if sess != nil {
		t.Fatalf("expected nil session outside Tern, got %T", sess)
	}
}

func TestOpenDeclinesInsideMultiplexerOrOptOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"tmux", map[string]string{"TERM_PROGRAM": "tern", "TMUX": "/tmp/tmux-1"}},
		{"optout", map[string]string{"TERM_PROGRAM": "tern", "PIG_TUI_NATIVE": "0"}},
		{"tsp-off", map[string]string{"TERM_PROGRAM": "tern", "TERN_TSP": "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := Frontend().Open(fe.Env{
				Getenv: func(k string) string { return tc.env[k] },
			})
			if err != nil {
				t.Fatalf("Open error: %v", err)
			}
			if sess != nil {
				t.Fatalf("expected nil session for %s, got %T", tc.name, sess)
			}
		})
	}
}

func TestBuildViewRendersWelcomeToolsEditorAndFooter(t *testing.T) {
	s := newSession(fe.Env{Columns: 120})
	if err := s.Apply(fe.Frame{
		Ops: []fe.Op{
			{
				Kind:   fe.Insert,
				Region: fe.RegionMain,
				ID:     "tool-1",
				Index:  0,
				Node: fe.ToolCard{
					Name:   "sleep_remember",
					Status: fe.ToolDone,
					Output: "Recorded T1 memory",
				},
			},
			{
				Kind:   fe.Insert,
				Region: fe.RegionDock,
				ID:     "editor",
				Index:  0,
				Node:   fe.Editor{Placeholder: "Ask anything...", Sendable: true},
			},
			{
				Kind:   fe.Insert,
				Region: fe.RegionDock,
				ID:     "footer",
				Index:  1,
				Node: fe.Footer{
					Model:             "porter-1",
					Cwd:               "/tmp/work",
					ExtensionStatuses: []string{"PLAN [read-only]", "sleep T0:0 T1:1 T2:0"},
				},
			},
		},
	}); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	view := s.buildViewLocked()
	rec := tern.NewReconciler(surfaceID)
	ops, err := rec.Diff(view)
	if err != nil {
		t.Fatalf("Reconciler.Diff failed: %v", err)
	}
	raw, err := json.Marshal(ops)
	if err != nil {
		t.Fatalf("json.Marshal ops: %v", err)
	}
	wire := string(raw)
	for _, want := range []string{
		"community-packs.welcome",
		"pig-community-packs v0.1.0",
		"Sleep Remember",
		"Recorded T1 memory",
		"community-packs.composer",
		"community-packs.footer",
		"PLAN [read-only]",
		"sleep T0:0 T1:1 T2:0",
	} {
		if !strings.Contains(wire, want) {
			t.Fatalf("expected %q in TSP wire ops, got: %s", want, wire)
		}
	}
}
