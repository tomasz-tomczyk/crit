package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func TestInstallIntegration_Antigravity(t *testing.T) {
	for _, global := range []bool{false, true} {
		name := "project"
		if global {
			name = "global"
		}
		t.Run(name, func(t *testing.T) {
			bin := isolateAgentPATH(t)
			writeStubBinary(t, bin, "agy", "1.5.32")

			home := t.TempDir()
			project := t.TempDir()
			testutil.SetHome(t, home)

			cwd := project
			skillsDir := filepath.Join(project, ".agents", "skills")
			location := locationProject
			if global {
				cwd = home
				skillsDir = filepath.Join(home, ".gemini", "config", "skills")
				location = locationHome
			}
			t.Chdir(cwd)

			if got := checkMissingIntegrations(project, home); !slices.Equal(got, []string{"antigravity"}) {
				t.Fatalf("uninstalled antigravity integration: got %v, want [antigravity]", got)
			}
			if err := installIntegration("antigravity", false); err != nil {
				t.Fatal(err)
			}
			if got := checkMissingIntegrations(project, home); len(got) != 0 {
				t.Fatalf("installed integration still missing: %v", got)
			}

			for _, skill := range []string{"crit", "crit-cli", "crit-story"} {
				assertSkillMatchesEmbedded(t, "antigravity", skill, filepath.Join(skillsDir, skill, "SKILL.md"))
			}

			var found bool
			for _, st := range detectInstalledIntegrations(project, home) {
				if st.Agent == "antigravity" {
					found = true
					if st.Status != "current" || st.Location != location {
						t.Fatalf("installed antigravity status = %+v, want current at %s", st, location)
					}
				}
			}
			if !found {
				t.Fatalf("antigravity not detected after install at %s", location)
			}

			dest := filepath.Join(skillsDir, "crit", "SKILL.md")
			const custom = "user-edited skill\n"
			if err := os.WriteFile(dest, []byte(custom), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := installIntegration("antigravity", false); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != custom {
				t.Fatalf("reinstall overwrote user-edited skill: %q", got)
			}

			staleFound := false
			for _, sf := range checkInstalledIntegrations(project, home) {
				if sf.agent == "antigravity" && sf.dest == dest && sf.location == location {
					staleFound = true
				}
			}
			if !staleFound {
				t.Fatalf("modified antigravity skill at %s not detected as stale", dest)
			}

			if err := installIntegration("antigravity", true); err != nil {
				t.Fatal(err)
			}
			assertSkillMatchesEmbedded(t, "antigravity", "crit", dest)
			for _, sf := range checkInstalledIntegrations(project, home) {
				if sf.agent == "antigravity" {
					t.Fatalf("forced reinstall left stale antigravity skill: %+v", sf)
				}
			}
		})
	}
}

func TestDetectPresentAgents_Antigravity(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, bin, home string)
		wantSeen bool
	}{
		{
			name: "agy binary on PATH",
			setup: func(t *testing.T, bin, _ string) {
				writeStubBinary(t, bin, "agy", "1.5.32")
			},
			wantSeen: true,
		},
		{
			name: "gemini config dir",
			setup: func(t *testing.T, _, home string) {
				if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantSeen: true,
		},
		{
			name: "antigravity-cli dir",
			setup: func(t *testing.T, _, home string) {
				if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantSeen: true,
		},
		{
			name: "antigravity app dir",
			setup: func(t *testing.T, _, home string) {
				if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantSeen: true,
		},
		{
			name: "plain gemini CLI settings does not match antigravity",
			setup: func(t *testing.T, _, home string) {
				testutil.WriteFile(t, filepath.Join(home, ".gemini", "settings.json"), `{}`)
			},
			wantSeen: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := isolateAgentPATH(t)
			home := t.TempDir()
			tt.setup(t, bin, home)

			got := detectPresentAgents(home)
			if slices.Contains(got, "antigravity") != tt.wantSeen {
				t.Fatalf("detectPresentAgents = %v, want antigravity present=%v", got, tt.wantSeen)
			}
			if tt.wantSeen && slices.Contains(got, "gemini") {
				t.Fatalf("antigravity-only setup should not falsely detect gemini: %v", got)
			}
			if !slices.Contains(availableIntegrations(), "antigravity") {
				t.Fatal("antigravity missing from available integrations")
			}
		})
	}
}
