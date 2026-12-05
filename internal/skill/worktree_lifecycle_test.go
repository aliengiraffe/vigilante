package skill

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	skillassets "github.com/nicobistolfi/vigilante"
	ghcli "github.com/nicobistolfi/vigilante/internal/github"
	"github.com/nicobistolfi/vigilante/internal/state"
)

var worktreeLifecycleGuidance = []string{
	"## Worktree Lifecycle",
	"Use the supplied worktree path exactly as given, whatever its layout.",
	"Vigilante owns worktree acquisition and release.",
	"do not run `treehouse get`, `treehouse return`, `treehouse destroy`",
	"they do not mean services are running or that setup and validation may be skipped",
}

var pooledServiceGuidance = []string{
	"## Pooled Worktrees",
	"never by the directory leaf alone",
	"do not establish that services are running or healthy",
	"Tear down only the services this session started",
}

func worktreeLifecycleSkillNames() []string {
	names := []string{}
	for _, name := range VigilanteSkillNames() {
		if strings.HasPrefix(name, VigilanteIssueImplementation) || name == VigilanteConflictResolution {
			names = append(names, name)
		}
	}
	return names
}

func assertContainsAll(t *testing.T, label string, body string, want []string) {
	t.Helper()
	for _, text := range want {
		if !strings.Contains(body, text) {
			t.Fatalf("%s missing guidance %q", label, text)
		}
	}
}

func TestEmbeddedSkillsIncludeWorktreeLifecycleGuidance(t *testing.T) {
	names := worktreeLifecycleSkillNames()
	if len(names) < 20 {
		t.Fatalf("expected every implementation skill plus conflict resolution, got %v", names)
	}
	for _, name := range names {
		data, err := fs.ReadFile(skillassets.Skills, "skills/"+name+"/SKILL.md")
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		assertContainsAll(t, "embedded "+name, string(data), worktreeLifecycleGuidance)
	}
	for _, name := range []string{VigilanteLocalServiceDependencies, DockerComposeLaunch} {
		data, err := fs.ReadFile(skillassets.Skills, "skills/"+name+"/SKILL.md")
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		assertContainsAll(t, "embedded "+name, string(data), pooledServiceGuidance)
	}
}

func TestInstalledSkillsIncludeWorktreeLifecycleGuidanceForEveryRuntime(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	for _, runtime := range []string{RuntimeCodex, RuntimeClaude, RuntimeGemini} {
		dir := t.TempDir()
		if err := EnsureInstalled(runtime, dir); err != nil {
			t.Fatalf("%s: %v", runtime, err)
		}
		for _, name := range worktreeLifecycleSkillNames() {
			data, err := os.ReadFile(filepath.Join(dir, "skills", name, "SKILL.md"))
			if err != nil {
				t.Fatalf("%s: read %s: %v", runtime, name, err)
			}
			assertContainsAll(t, runtime+" installed "+name, string(data), worktreeLifecycleGuidance)
		}
		for _, name := range []string{VigilanteLocalServiceDependencies, DockerComposeLaunch} {
			data, err := os.ReadFile(filepath.Join(dir, "skills", name, "SKILL.md"))
			if err != nil {
				t.Fatalf("%s: read %s: %v", runtime, name, err)
			}
			assertContainsAll(t, runtime+" installed "+name, string(data), pooledServiceGuidance)
		}
	}
}

func TestPromptsDescribeWorktreeOwnership(t *testing.T) {
	target := state.WatchTarget{Repo: "owner/repo", Path: "/repo", Branch: "main"}
	issue := ghcli.Issue{Number: 1, Title: "T", URL: "u"}
	pooled := state.Session{
		IssueNumber:   1,
		Branch:        "vigilante/issue-1-t",
		WorktreePath:  "/pool/slot 1/repo",
		WorktreeLease: &state.WorktreeLease{Backend: "treehouse", ID: "lease-1"},
	}
	prompts := map[string]string{
		"issue":    BuildIssuePromptForRuntime(RuntimeCodex, target, issue, pooled),
		"conflict": BuildConflictResolutionPromptForRuntime(RuntimeCodex, target, pooled, ghcli.PullRequest{Number: 2}),
	}
	for name, prompt := range prompts {
		if !strings.Contains(prompt, "Worktree path: /pool/slot 1/repo") || !strings.Contains(prompt, "Treehouse pool slot leased by Vigilante (lease lease-1)") {
			t.Fatalf("%s prompt missing pooled worktree context:\n%s", name, prompt)
		}
	}

	legacy := pooled
	legacy.WorktreeLease = nil
	legacy.WorktreePath = "/repo/.worktrees/vigilante/issue-1"
	if got := WorktreeLifecyclePromptLine(legacy); !strings.Contains(got, "Vigilante created this worktree") || strings.Contains(got, "Treehouse") {
		t.Fatalf("unexpected legacy lifecycle line %q", got)
	}
	released := pooled
	released.WorktreeLease = &state.WorktreeLease{Backend: "treehouse", ID: "lease-1", ReleasedAt: "t"}
	if strings.Contains(WorktreeLifecyclePromptLine(released), "lease-1") {
		t.Fatal("released lease must not be described as held")
	}
}
