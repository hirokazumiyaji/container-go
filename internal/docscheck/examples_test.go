package docscheck

import (
	"go/doc"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPackageExamplesCoverPublicAPI keeps pkg.go.dev showing usage examples
// for the entry points a new user reaches for first. The examples need a
// container backend, so they must be compile-only (no Output comment) and must
// not run during the default test suite.
func TestPackageExamplesCoverPublicAPI(t *testing.T) {
	checks := []struct {
		file  string
		names []string
	}{
		{
			file:  "example_test.go",
			names: []string{"", "Run", "Container_Endpoint", "Cleanup", "WithReuse"},
		},
		{
			file: "wait/example_test.go",
			names: []string{
				"ForExec",
				"ForExit",
				"ForFunc",
				"ForHealthcheck",
				"ForHTTP",
				"ForLog",
				"ForListeningPort",
				"ForExposedPort",
				"ForSQL",
				"ForAll",
				"ForAny",
			},
		},
	}
	for _, check := range checks {
		file := parseGoFile(t, check.file)
		found := make(map[string]bool)
		for _, example := range doc.Examples(file) {
			found[example.Name] = true
			if example.Output != "" || example.EmptyOutput {
				t.Errorf("%s: Example%s declares expected output; backend-dependent examples must be compile-only", check.file, example.Name)
			}
		}
		for _, name := range check.names {
			if !found[name] {
				t.Errorf("%s: missing Example%s", check.file, name)
			}
		}
	}
}

func TestReadmeQuickstartFollowsInstallation(t *testing.T) {
	checks := []struct {
		file         string
		installation string
		quickstart   string
	}{
		{file: "README.md", installation: "## Installation", quickstart: "## Quickstart"},
		{file: "README.ja.md", installation: "## インストール", quickstart: "## クイックスタート"},
	}
	for _, check := range checks {
		data, err := os.ReadFile(filepath.Join(repositoryRoot(t), check.file))
		if err != nil {
			t.Fatalf("read %s: %v", check.file, err)
		}
		lines := strings.Split(string(data), "\n")
		installLine := -1
		for i, line := range lines {
			if strings.TrimSpace(line) == check.installation {
				installLine = i
				break
			}
		}
		if installLine == -1 {
			t.Errorf("%s: installation heading %q not found", check.file, check.installation)
			continue
		}
		nextHeading := ""
		for _, line := range lines[installLine+1:] {
			if strings.HasPrefix(line, "## ") {
				nextHeading = strings.TrimSpace(line)
				break
			}
		}
		if nextHeading != check.quickstart {
			t.Errorf("%s: heading after installation is %q, want %q", check.file, nextHeading, check.quickstart)
		}
	}
}

func TestPackageDocPutsQuickstartBeforeReaperDetails(t *testing.T) {
	file := parseGoFile(t, "doc.go")
	if file.Doc == nil {
		t.Fatal("doc.go has no package doc comment")
	}
	doc := file.Doc.Text()
	quickstart := strings.Index(doc, "# Quickstart")
	if quickstart == -1 {
		t.Fatal("doc.go package doc has no Quickstart section")
	}
	reaper := strings.Index(doc, "# Watchdog reaper")
	if reaper == -1 {
		t.Fatal("doc.go package doc has no Watchdog reaper section")
	}
	if quickstart > reaper {
		t.Error("doc.go puts reaper details before the Quickstart section")
	}
	if !strings.Contains(doc[quickstart:reaper], "func TestRedis") {
		t.Error("doc.go Quickstart section has no minimal example")
	}
}
