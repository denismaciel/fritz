package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSkills(t *testing.T) {
	root := t.TempDir()
	validDir := filepath.Join(root, "task-pack-create")
	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(validDir, "SKILL.md"), []byte(`---
name: task-pack-create
description: Create task packs
---

# Skill
Use it.`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	disabledDir := filepath.Join(root, "secret-skill")
	if err := os.MkdirAll(disabledDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(disabledDir, "SKILL.md"), []byte(`---
description: Hidden
disable-model-invocation: true
---

hidden`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	badDir := filepath.Join(root, "Bad Name")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "SKILL.md"), []byte(`---
name: Bad Name
---

missing desc`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	result := Load(LoadOptions{Paths: []string{root}})
	if len(result.Skills) != 2 {
		t.Fatalf("Skills = %#v", result.Skills)
	}
	if result.Skills[0].Name != "secret-skill" && result.Skills[1].Name != "secret-skill" {
		t.Fatalf("Skills = %#v", result.Skills)
	}
	if result.Skills[0].Name != "task-pack-create" && result.Skills[1].Name != "task-pack-create" {
		t.Fatalf("Skills = %#v", result.Skills)
	}
	var hidden Skill
	for _, item := range result.Skills {
		if item.Name == "secret-skill" {
			hidden = item
		}
	}
	if !hidden.DisableModelInvocation {
		t.Fatalf("hidden skill = %#v", hidden)
	}
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected diagnostics")
	}
}

func TestFormatForPrompt(t *testing.T) {
	text := FormatForPrompt([]Skill{
		{
			Name:        "visible",
			Description: "Visible desc",
			FilePath:    "/tmp/visible/SKILL.md",
		},
		{
			Name:                   "hidden",
			Description:            "Hidden desc",
			FilePath:               "/tmp/hidden/SKILL.md",
			DisableModelInvocation: true,
		},
	})
	if strings.Contains(text, "hidden") {
		t.Fatalf("FormatForPrompt() = %q", text)
	}
	if !strings.Contains(text, "<available_skills>") || !strings.Contains(text, "visible") {
		t.Fatalf("FormatForPrompt() = %q", text)
	}
}

func TestExpandCommand(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "task-pack-create")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	path := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(path, []byte(`---
description: Create task packs
---

Use this skill.`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	skills := []Skill{{
		Name:        "task-pack-create",
		Description: "Create task packs",
		FilePath:    path,
		BaseDir:     skillDir,
	}}

	expanded, ok, err := ExpandCommand("/skill:task-pack-create build a pack", skills)
	if err != nil {
		t.Fatalf("ExpandCommand() error = %v", err)
	}
	if !ok {
		t.Fatal("expected expansion")
	}
	if !strings.Contains(expanded, `<skill name="task-pack-create" location="`) {
		t.Fatalf("expanded = %q", expanded)
	}
	if !strings.Contains(expanded, "References are relative to "+skillDir+".") {
		t.Fatalf("expanded = %q", expanded)
	}
	if !strings.Contains(expanded, "build a pack") {
		t.Fatalf("expanded = %q", expanded)
	}
}

func TestExpandCommandUnknownSkill(t *testing.T) {
	_, _, err := ExpandCommand("/skill:nope", nil)
	if err == nil || err.Error() != `unknown skill "nope"` {
		t.Fatalf("ExpandCommand() error = %v", err)
	}
	_, _, err = ExpandCommand("/skill:nope\nwith body", nil)
	if err == nil || err.Error() != `unknown skill "nope"` {
		t.Fatalf("ExpandCommand(newline unknown) error = %v", err)
	}
}

func TestExpandCommandWhitespaceAndNewlines(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "task-pack-create")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	path := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(path, []byte("---\ndescription: Create task packs\n---\n\nUse this skill."), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	skills := []Skill{{
		Name:        "task-pack-create",
		Description: "Create task packs",
		FilePath:    path,
		BaseDir:     skillDir,
	}}

	cases := []struct {
		name     string
		input    string
		wantArgs string
	}{
		{
			name:     "newline_with_multiline_body",
			input:    "/skill:task-pack-create\nline 1\nline 2",
			wantArgs: "line 1\nline 2",
		},
		{
			name:     "crlf_with_body",
			input:    "/skill:task-pack-create\r\nhello crlf",
			wantArgs: "hello crlf",
		},
		{
			name:     "tab_separator",
			input:    "/skill:task-pack-create\twith tabs",
			wantArgs: "with tabs",
		},
		{
			name:     "trailing_newline_no_args",
			input:    "/skill:task-pack-create\n",
			wantArgs: "",
		},
		{
			name:     "bare_command_no_args",
			input:    "/skill:task-pack-create",
			wantArgs: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expanded, ok, err := ExpandCommand(tc.input, skills)
			if err != nil {
				t.Fatalf("ExpandCommand(%q) error = %v", tc.input, err)
			}
			if !ok {
				t.Fatalf("ExpandCommand(%q) ok = false, want true", tc.input)
			}
			if !strings.Contains(expanded, `<skill name="task-pack-create"`) {
				t.Fatalf("expanded = %q", expanded)
			}
			if tc.wantArgs == "" {
				if !strings.HasSuffix(expanded, "</skill>") {
					t.Fatalf("expected no trailing args, got %q", expanded)
				}
			} else {
				if !strings.HasSuffix(expanded, "</skill>\n\n"+tc.wantArgs) {
					t.Fatalf("expanded = %q, want suffix %q", expanded, "</skill>\n\n"+tc.wantArgs)
				}
			}
		})
	}
}

func TestLoadSkillsFollowsDirectorySymlinks(t *testing.T) {
	store := t.TempDir()
	root := t.TempDir()

	// Direct symlink to a skill directory (Nix/dotfiles pattern).
	directTarget := filepath.Join(store, "hash123-real-skill")
	if err := os.MkdirAll(directTarget, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(directTarget, "SKILL.md"), []byte("---\ndescription: Linked direct skill\n---\n\nDirect body."), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(directTarget, filepath.Join(root, "linked-skill")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	// Symlink to a nested container directory containing skills.
	packTarget := filepath.Join(store, "pack", "nested-skill")
	if err := os.MkdirAll(packTarget, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(packTarget, "SKILL.md"), []byte("---\nname: nested-skill\ndescription: Nested via symlinked dir\n---\n\nNested body."), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(filepath.Join(store, "pack"), filepath.Join(root, "linked-pack")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	// Symlinked root-level markdown file.
	standaloneTarget := filepath.Join(store, "standalone.md")
	if err := os.WriteFile(standaloneTarget, []byte("---\nname: standalone-link\ndescription: Standalone symlink\n---\n\nBody."), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(standaloneTarget, filepath.Join(root, "standalone.md")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	// Broken symlink should emit a diagnostic without failing valid skills.
	if err := os.Symlink(filepath.Join(store, "does-not-exist"), filepath.Join(root, "broken-link")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	result := Load(LoadOptions{Paths: []string{root}})
	if len(result.Skills) != 3 {
		t.Fatalf("Skills = %#v, Diagnostics = %#v", result.Skills, result.Diagnostics)
	}
	byName := map[string]Skill{}
	for _, s := range result.Skills {
		byName[s.Name] = s
	}
	if got, ok := byName["linked-skill"]; !ok || got.Description != "Linked direct skill" {
		t.Fatalf("missing or wrong linked-skill: %#v", byName)
	}
	if got, ok := byName["nested-skill"]; !ok || got.Description != "Nested via symlinked dir" {
		t.Fatalf("missing or wrong nested-skill: %#v", byName)
	}
	if got, ok := byName["standalone-link"]; !ok || got.Description != "Standalone symlink" {
		t.Fatalf("missing or wrong standalone-link: %#v", byName)
	}
	if len(result.Diagnostics) == 0 {
		t.Fatal("expected diagnostic for broken symlink")
	}
}

func TestLoadSkillsSymlinkCycleProtection(t *testing.T) {
	root := t.TempDir()

	validDir := filepath.Join(root, "good-skill")
	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(validDir, "SKILL.md"), []byte("---\ndescription: Good skill\n---\n\nBody."), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Direct self-cycle: root/self -> root
	if err := os.Symlink(root, filepath.Join(root, "self")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	// Mutual cycle: root/a/to-b -> root/b, root/b/to-a -> root/a
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Symlink(dirB, filepath.Join(dirA, "to-b")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	if err := os.Symlink(dirA, filepath.Join(dirB, "to-a")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	result := Load(LoadOptions{Paths: []string{root}})
	if len(result.Skills) != 1 || result.Skills[0].Name != "good-skill" {
		t.Fatalf("Skills = %#v, want [good-skill]", result.Skills)
	}
	foundCycleDiag := false
	for _, d := range result.Diagnostics {
		if strings.Contains(d.Message, "symlink cycle") {
			foundCycleDiag = true
			break
		}
	}
	if !foundCycleDiag {
		t.Fatalf("expected symlink cycle diagnostic, got %#v", result.Diagnostics)
	}
}

func TestLoadSkillsOverridePrecedence(t *testing.T) {
	globalRoot := t.TempDir()
	projectRoot := t.TempDir()
	explicitFile := filepath.Join(t.TempDir(), "explicit-shared.md")

	writeSkill := func(dir, name, desc string) {
		t.Helper()
		sdir := filepath.Join(dir, name)
		if err := os.MkdirAll(sdir, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n\n" + desc
		if err := os.WriteFile(filepath.Join(sdir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	writeSkill(globalRoot, "shared", "from-global")
	writeSkill(globalRoot, "global-only", "only-global")
	writeSkill(projectRoot, "shared", "from-project")
	if err := os.WriteFile(explicitFile, []byte("---\nname: shared\ndescription: from-explicit\n---\n\nfrom-explicit"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Project overrides global cleanly.
	res := Load(LoadOptions{Paths: []string{globalRoot, projectRoot}})
	if len(res.Diagnostics) != 0 {
		t.Fatalf("expected no diagnostics for cross-root override, got %#v", res.Diagnostics)
	}
	if len(res.Skills) != 2 {
		t.Fatalf("Skills = %#v", res.Skills)
	}
	byName := map[string]Skill{}
	for _, s := range res.Skills {
		byName[s.Name] = s
	}
	if byName["shared"].Description != "from-project" {
		t.Fatalf("shared = %#v, want from-project", byName["shared"])
	}

	// Explicit overrides project and global cleanly.
	res2 := Load(LoadOptions{Paths: []string{globalRoot, projectRoot, explicitFile}})
	if len(res2.Diagnostics) != 0 {
		t.Fatalf("expected no diagnostics for explicit override, got %#v", res2.Diagnostics)
	}
	byName2 := map[string]Skill{}
	for _, s := range res2.Skills {
		byName2[s.Name] = s
	}
	if byName2["shared"].Description != "from-explicit" {
		t.Fatalf("shared = %#v, want from-explicit", byName2["shared"])
	}

	// Intra-root duplicate still produces collision diagnostic.
	dupRoot := t.TempDir()
	for _, sub := range []string{"alpha", "beta"} {
		sdir := filepath.Join(dupRoot, sub)
		if err := os.MkdirAll(sdir, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(sdir, "SKILL.md"), []byte("---\nname: dup\ndescription: "+sub+"\n---\n\n"+sub), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	resDup := Load(LoadOptions{Paths: []string{dupRoot}})
	if len(resDup.Skills) != 1 || resDup.Skills[0].Description != "alpha" {
		t.Fatalf("dup Skills = %#v", resDup.Skills)
	}
	if len(resDup.Diagnostics) != 1 || !strings.Contains(resDup.Diagnostics[0].Message, "skill name collision: dup") {
		t.Fatalf("dup Diagnostics = %#v", resDup.Diagnostics)
	}
}

func TestLoadSkillsRejectsInvalidNames(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		dir     string
		content string
	}{
		{
			dir:     "bad-frontmatter",
			content: "---\nname: Bad Name\ndescription: Has valid description but invalid name\n---\n\nBody.",
		},
		{
			dir:     "Bad_Dir_Name",
			content: "---\ndescription: Inherits invalid dir name\n---\n\nBody.",
		},
		{
			dir:     "double-hyphen",
			content: "---\nname: bad--name\ndescription: Double hyphen\n---\n\nBody.",
		},
		{
			dir:     "leading-hyphen",
			content: "---\nname: -bad\ndescription: Leading hyphen\n---\n\nBody.",
		},
	}
	for _, tc := range cases {
		sdir := filepath.Join(root, tc.dir)
		if err := os.MkdirAll(sdir, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(sdir, "SKILL.md"), []byte(tc.content), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	result := Load(LoadOptions{Paths: []string{root}})
	if len(result.Skills) != 0 {
		t.Fatalf("expected invalid skills to be rejected, got %#v", result.Skills)
	}
	if len(result.Diagnostics) != len(cases) {
		t.Fatalf("expected %d diagnostics, got %#v", len(cases), result.Diagnostics)
	}
	for _, d := range result.Diagnostics {
		if !strings.Contains(d.Message, "invalid skill name:") {
			t.Fatalf("unexpected diagnostic: %#v", d)
		}
	}
}
