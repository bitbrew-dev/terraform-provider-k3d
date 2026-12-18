package imagebuild

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func digest(t *testing.T, spec Spec) string {
	t.Helper()
	value, err := Digest(spec)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestDigestTracksContext(t *testing.T) {
	base := func() map[string]string {
		return map[string]string{
			"Dockerfile":         "FROM scratch\nCOPY . /\n",
			"main.go":            "package main",
			"logs/debug.log":     "one",
			"logs/keep.log":      "keep",
			".dockerignore":      "logs\n",
			"nested/.gitignore":  "x",
			"nested/deep/a.json": "{}",
		}
	}

	tests := []struct {
		name    string
		prepare map[string]string
		change  map[string]string
		changes bool
	}{
		{name: "source file", change: map[string]string{"main.go": "package other"}, changes: true},
		{name: "new file", change: map[string]string{"new.go": ""}, changes: true},
		{name: "Dockerfile", change: map[string]string{"Dockerfile": "FROM scratch\n"}, changes: true},
		{name: "ignored file", change: map[string]string{"logs/debug.log": "two"}, changes: false},
		{
			name:    "re-included file",
			prepare: map[string]string{".dockerignore": "logs\n!logs/keep.log\n"},
			change:  map[string]string{"logs/keep.log": "changed"},
			changes: true,
		},
		{
			name:    "ignored file beside a re-included one",
			prepare: map[string]string{".dockerignore": "logs\n!logs/keep.log\n"},
			change:  map[string]string{"logs/debug.log": "two"},
			changes: false,
		},
		{
			name:    "Dockerfile that is ignored",
			prepare: map[string]string{".dockerignore": "Dockerfile\n"},
			change:  map[string]string{"Dockerfile": "FROM scratch\n"},
			changes: true,
		},
		{
			name:    "ignore file named after the Dockerfile wins",
			prepare: map[string]string{"Dockerfile.dockerignore": "main.go\n"},
			change:  map[string]string{"main.go": "package other"},
			changes: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := base()
			for name, content := range tt.prepare {
				before[name] = content
			}
			after := map[string]string{}
			for name, content := range before {
				after[name] = content
			}
			for name, content := range tt.change {
				after[name] = content
			}

			first := digest(t, Spec{SrcPath: writeFiles(t, before)})
			second := digest(t, Spec{SrcPath: writeFiles(t, after)})
			if changed := first != second; changed != tt.changes {
				t.Errorf("digest changed = %t, want %t", changed, tt.changes)
			}
		})
	}
}

func TestDigestTracksBuildInputs(t *testing.T) {
	dir := writeFiles(t, map[string]string{"Dockerfile": "FROM scratch\n", "other.Dockerfile": "FROM scratch\nLABEL a=b\n"})

	specs := map[string]Spec{
		"plain":            {SrcPath: dir},
		"argument":         {SrcPath: dir, BuildArgs: map[string]string{"A": "1"}},
		"argument value":   {SrcPath: dir, BuildArgs: map[string]string{"A": "2"}},
		"joined argument":  {SrcPath: dir, BuildArgs: map[string]string{"A1": ""}},
		"target":           {SrcPath: dir, Target: "A"},
		"other Dockerfile": {SrcPath: dir, Dockerfile: "other.Dockerfile"},
	}
	seen := map[string]string{}
	for name, spec := range specs {
		value := digest(t, spec)
		if other, ok := seen[value]; ok {
			t.Errorf("%s and %s have the same digest", name, other)
		}
		seen[value] = name
	}

	absolute := Spec{SrcPath: dir, Dockerfile: filepath.Join(dir, "Dockerfile")}
	if digest(t, absolute) != digest(t, specs["plain"]) {
		t.Error("an absolute Dockerfile path changed the digest")
	}
}

func TestDigestTracksModeAndLinks(t *testing.T) {
	dir := writeFiles(t, map[string]string{"Dockerfile": "FROM scratch\n", "run.sh": "echo"})
	before := digest(t, Spec{SrcPath: dir})

	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	executable := digest(t, Spec{SrcPath: dir})
	if before == executable {
		t.Error("making a file executable did not change the digest")
	}

	if err := os.Symlink("missing-target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if executable == digest(t, Spec{SrcPath: dir}) {
		t.Error("adding a link did not change the digest")
	}
}

func TestDigestErrors(t *testing.T) {
	file := filepath.Join(writeFiles(t, map[string]string{"Dockerfile": ""}), "Dockerfile")
	for name, path := range map[string]string{
		"missing folder":     filepath.Join(t.TempDir(), "missing"),
		"missing Dockerfile": t.TempDir(),
		"not a folder":       file,
	} {
		if _, err := Digest(Spec{SrcPath: path}); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestTag(t *testing.T) {
	tag := Tag(digest(t, Spec{SrcPath: writeFiles(t, map[string]string{"Dockerfile": "FROM scratch\n"})}))
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(tag) {
		t.Errorf("tag = %q, want 16 hex characters", tag)
	}
}

func TestCheckName(t *testing.T) {
	for name, valid := range map[string]bool{
		"my-app":             true,
		"team/my-app":        true,
		"ghcr.io/org/my-app": true,
		"localhost:5000/app": true,
		"my-app:1.0":         false,
		"My-App":             false,
		"":                   false,
		"my-app@sha256:" + strings.Repeat("a", 64): false,
	} {
		if err := CheckName(name); (err == nil) != valid {
			t.Errorf("CheckName(%q) = %v, want valid %t", name, err, valid)
		}
	}
}

func TestBuildCommand(t *testing.T) {
	got := buildCommand(Spec{SrcPath: "/src", Target: "prod", BuildArgs: map[string]string{"B": "2", "A": "1"}}, "app:tag")
	want := []string{
		"buildx", "build", "--load", "--progress=plain", "--tag", "app:tag", "--file", filepath.Join("/src", "Dockerfile"),
		"--target", "prod", "--build-arg", "A=1", "--build-arg", "B=2", "--", "/src",
	}
	if !slices.Equal(got, want) {
		t.Errorf("command = %q, want %q", got, want)
	}
}

func TestBuildNeedsDocker(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	err := Build(context.Background(), Spec{SrcPath: t.TempDir()}, "app:tag")
	if err == nil || !strings.Contains(err.Error(), "needs the Docker CLI") {
		t.Errorf("error = %v, want one about the Docker CLI", err)
	}
}

func TestLastLines(t *testing.T) {
	if got := lastLines("a\nb\nc\n", 2); got != "b\nc" {
		t.Errorf("lastLines = %q", got)
	}
	if got := lastLines("a", 2); got != "a" {
		t.Errorf("lastLines = %q", got)
	}
}
