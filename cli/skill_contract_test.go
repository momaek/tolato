package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// skills/tolato/SKILL.md is served to users' coding agents (via /skill.md) as
// the manual for this CLI. An agent follows it literally, so every command and
// flag it names must exist; otherwise the agent burns turns on usage errors.
// The CLI's own usage text is the source of truth.

func readSkill(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../skills/tolato/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSkillCommandsExist(t *testing.T) {
	skill := readSkill(t)
	// "tolato nodes list", "tolato auth login", "tolato exec" …
	re := regexp.MustCompile(`\btolato ([a-z]+)(?: ([a-z]+))?`)
	subcommands := map[string]bool{}
	for _, line := range strings.Split(usage, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "tolato" {
			subcommands[f[1]] = true
			if len(f) >= 3 && regexp.MustCompile(`^[a-z]+$`).MatchString(f[2]) {
				subcommands[f[1]+" "+f[2]] = true
			}
		}
	}
	for _, m := range re.FindAllStringSubmatch(skill, -1) {
		top := m[1]
		if !subcommands[top] {
			t.Errorf("SKILL.md mentions `tolato %s`, which the CLI does not have", top)
			continue
		}
		if m[2] != "" && hasSubcommands(subcommands, top) && !subcommands[top+" "+m[2]] {
			t.Errorf("SKILL.md mentions `tolato %s %s`, which the CLI does not have", top, m[2])
		}
	}
}

func hasSubcommands(set map[string]bool, top string) bool {
	for k := range set {
		if strings.HasPrefix(k, top+" ") {
			return true
		}
	}
	return false
}

func TestSkillFlagsExist(t *testing.T) {
	skill := readSkill(t)
	for _, m := range regexp.MustCompile(`(?:^|[\s\x60(\[])(--[a-z][a-z-]+)`).FindAllStringSubmatch(skill, -1) {
		if !strings.Contains(usage, m[1]) {
			t.Errorf("SKILL.md mentions flag %s, which the CLI usage does not document", m[1])
		}
	}
}

// The skill tells agents to download tolato-<os>-<arch> from cli-latest; the
// release workflow must keep publishing exactly that name.
func TestSkillDownloadNameMatchesRelease(t *testing.T) {
	skill := readSkill(t)
	wf, err := os.ReadFile("../.github/workflows/release-cli.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(skill, "/releases/download/cli-latest/tolato-") {
		t.Error("SKILL.md no longer points at /releases/download/cli-latest/tolato-<os>-<arch>")
	}
	if !strings.Contains(string(wf), `OUT="tolato-${GOOS}-${GOARCH}"`) || !strings.Contains(string(wf), "tag_name: cli-latest") {
		t.Error("release-cli.yml no longer publishes tolato-<os>-<arch> under cli-latest, which SKILL.md tells agents to download")
	}
}
