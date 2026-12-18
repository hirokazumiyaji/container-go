// Package docscheck keeps user-facing documentation from presenting a
// closed issue as a current limitation.
//
// The rule is a test rather than a checklist so `go test ./...` catches a
// regression without network access or the `gh` CLI. Release history and
// issue numbers belong in CHANGELOG.md, not in a current-behavior claim.
package docscheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// documentationFiles are the files that describe current behavior. The
// CHANGELOG is deliberately absent: historical issue references there are
// legitimate.
var documentationFiles = []string{
	"README.md",
	"README.ja.md",
	"docs/design.md",
	"docs/design.ja.md",
	"doc.go",
}

// staleLimitationPatterns match the phrasing used when a document presents
// pending issue work as a present constraint. They are intentionally narrow
// so a historical note, a release name, or an ordinary sentence is not
// flagged.
var staleLimitationPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"tracks an issue", regexp.MustCompile(`(?i)\btracks?\s+#\d+`)},
	{"issue tracks work", regexp.MustCompile(`(?i)#\d+\s+tracks?\b`)},
	{"tracked by an issue", regexp.MustCompile(`(?i)\btracked by\s+#\d+`)},
	{"a change must be applied", regexp.MustCompile(`(?i)\bmust be applied\b`)},
	{"blocked until an issue", regexp.MustCompile(`(?i)\buntil\s+#\d+`)},
	{"pending an issue", regexp.MustCompile(`(?i)\bpending\s+#\d+`)},
	{"follow-up issue boundaries", regexp.MustCompile(`(?i)follow-up issue (?:branches|boundaries)`)},
	{"issue が担当", regexp.MustCompile(`#\d+\s*が担当`)},
	{"issue を適用", regexp.MustCompile(`#\d+\s*を適用`)},
	{"issue を参照", regexp.MustCompile(`#\d+\s*を参照`)},
	{"後続 issue", regexp.MustCompile(`後続\s*(?:issue|課題)`)},
}

func TestDocumentationDoesNotPresentClosedIssuesAsCurrentLimitations(t *testing.T) {
	root := repositoryRoot(t)
	for _, name := range documentationFiles {
		path := filepath.Join(root, filepath.FromSlash(name))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if pattern := staleLimitationPattern(line); pattern != "" {
				t.Errorf("%s:%d: %s; describe current behavior instead (historical issue references belong in CHANGELOG.md)",
					name, i+1, pattern)
			}
		}
	}
}

func TestStaleLimitationPatternsMatchExamples(t *testing.T) {
	stale := []string{
		"Apple log options are tracked by #82.",
		"#82 tracks Apple log options.",
		"#82 must be applied before Apple support is documented.",
		"Do not use it until #89 is applied.",
		"Public validation is pending #102.",
		"See the follow-up issue boundaries.",
		"#82 が担当します。",
		"#82 を適用するまで使わないでください。",
		"#82 を参照してください。",
		"後続 issue の制約です。",
	}
	for _, line := range stale {
		if pattern := staleLimitationPattern(line); pattern == "" {
			t.Errorf("stale phrasing was not detected: %q", line)
		}
	}

	// These are ordinary release notes or current-behavior sentences, not
	// closed-issue-as-limitation claims.
	allowed := []string{
		"Fixed in #123.",
		"Apple Container has no --since log option.",
		"The reaper registers Docker's full 64-hex immutable ID.",
	}
	for _, line := range allowed {
		if pattern := staleLimitationPattern(line); pattern != "" {
			t.Errorf("ordinary sentence was flagged as %q: %q", pattern, line)
		}
	}
}

func TestWithPublishedPortDocumentsHostIPBinding(t *testing.T) {
	file := parseGoFile(t, "options_network.go")
	doc := funcDoc(file, "WithPublishedPort")
	if doc == "" {
		t.Fatal("WithPublishedPort has no doc comment")
	}
	doc = strings.Join(strings.Fields(doc), " ")
	if got := strings.Count(doc, "WithPublishedPort publishes a container port on the host"); got != 1 {
		t.Errorf("WithPublishedPort godoc repeats its opening sentence %d times:\n%s", got, doc)
	}
	for _, want := range []string{"Omitting host-ip", "all interfaces", "127.0.0.1"} {
		if !strings.Contains(doc, want) {
			t.Errorf("WithPublishedPort godoc must mention %q:\n%s", want, doc)
		}
	}
}

func TestGodocAvoidsUnexportedIdentifiers(t *testing.T) {
	checks := []struct {
		name      string
		doc       string
		forbidden []string
		required  []string
	}{
		{
			name:      "TerminateContainer",
			doc:       funcDoc(parseGoFile(t, "cleanup.go"), "TerminateContainer"),
			forbidden: []string{"terminateTimeout"},
			required:  []string{"30 seconds"},
		},
		{
			name:      "WithPruneTimeout",
			doc:       funcDoc(parseGoFile(t, "cleanup.go"), "WithPruneTimeout"),
			forbidden: []string{"defaultPruneTimeout"},
			required:  []string{"5-minute"},
		},
		{
			name:      "WithPruneParallelism",
			doc:       funcDoc(parseGoFile(t, "cleanup.go"), "WithPruneParallelism"),
			forbidden: []string{"defaultPruneParallelism"},
			required:  []string{"4 concurrent"},
		},
		{
			name:      "WithResponseMatcher",
			doc:       methodDoc(parseGoFile(t, "wait/http.go"), "HTTPStrategy", "WithResponseMatcher"),
			forbidden: []string{"maxDrainBytes"},
			required:  []string{"64 KiB"},
		},
		{
			name:      "CleanupError",
			doc:       valueDoc(parseGoFile(t, "cleanup_error.go"), "CleanupError"),
			forbidden: []string{"cli.Classify", "cli.CLIError", "summarized as text", "only as a message"},
			required:  []string{"*CLIError", "errors.As"},
		},
	}
	for _, check := range checks {
		if check.doc == "" {
			t.Errorf("%s has no doc comment", check.name)
			continue
		}
		for _, name := range check.forbidden {
			if strings.Contains(check.doc, name) {
				t.Errorf("%s godoc references unexported %q:\n%s", check.name, name, check.doc)
			}
		}
		for _, want := range check.required {
			if !strings.Contains(check.doc, want) {
				t.Errorf("%s godoc must mention %q:\n%s", check.name, want, check.doc)
			}
		}
	}
}

func TestGodocIsPlatformNeutral(t *testing.T) {
	resources := parseGoFile(t, "options_resources.go")
	for _, name := range []string{"WithCPUs", "WithMemory"} {
		doc := funcDoc(resources, name)
		if doc == "" {
			t.Errorf("%s has no doc comment", name)
			continue
		}
		if strings.Contains(doc, "VM") {
			t.Errorf("%s godoc assumes Apple's VM backend:\n%s", name, doc)
		}
	}
	mountDoc := valueDoc(parseGoFile(t, "options_mounts.go"), "MountBind")
	if mountDoc == "" {
		t.Fatal("MountBind has no doc comment")
	}
	if strings.Contains(mountDoc, "virtiofs") {
		t.Errorf("MountBind godoc assumes Apple's virtiofs backend:\n%s", mountDoc)
	}
}

func TestWaitPackageDocDescribesHealthcheck(t *testing.T) {
	file := parseGoFile(t, "wait/wait.go")
	if file.Doc == nil {
		t.Fatal("wait package has no doc comment")
	}
	doc := strings.Join(strings.Fields(file.Doc.Text()), " ")
	if strings.Contains(doc, "every strategy") {
		t.Errorf("wait package doc claims every strategy probes client-side:\n%s", doc)
	}
	for _, want := range []string{"ForHealthcheck", "HEALTHCHECK"} {
		if !strings.Contains(doc, want) {
			t.Errorf("wait package doc must mention %q:\n%s", want, doc)
		}
	}
}

func TestSystemNotRunningErrorAndInspectInfoHaveGodoc(t *testing.T) {
	systemDoc := strings.TrimSpace(valueDoc(parseGoFile(t, "errors.go"), "SystemNotRunningError"))
	if systemDoc == "" {
		t.Error("SystemNotRunningError has no doc comment")
	} else {
		normalized := strings.Join(strings.Fields(systemDoc), " ")
		for _, want := range []string{"ErrSystemNotRunning", "errors.Is", "*CLIError", "errors.As", "joined error"} {
			if !strings.Contains(normalized, want) {
				t.Errorf("SystemNotRunningError godoc must mention %q:\n%s", want, normalized)
			}
		}
	}

	inspectFile := parseGoFile(t, "inspect.go")
	methods := 0
	for _, decl := range inspectFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
			continue
		}
		if receiverName(fn.Recv.List[0].Type) != "InspectInfo" || !ast.IsExported(fn.Name.Name) {
			continue
		}
		methods++
		if fn.Doc == nil || strings.TrimSpace(fn.Doc.Text()) == "" {
			t.Errorf("InspectInfo.%s has no doc comment", fn.Name.Name)
		}
	}
	if methods == 0 {
		t.Fatal("no exported InspectInfo methods found")
	}

	for _, name := range []string{"Labels", "Ports"} {
		doc := methodDoc(inspectFile, "InspectInfo", name)
		if strings.Contains(doc, "nil") {
			t.Errorf("InspectInfo.%s godoc must describe an empty result, not nil:\n%s", name, doc)
		}
		if !strings.Contains(doc, "empty") {
			t.Errorf("InspectInfo.%s godoc must mention an empty result:\n%s", name, doc)
		}
	}
	platformDoc := strings.Join(strings.Fields(methodDoc(inspectFile, "InspectInfo", "Platform")), " ")
	if !strings.Contains(platformDoc, "only the OS") {
		t.Errorf("InspectInfo.Platform godoc must allow an OS-only value:\n%s", platformDoc)
	}
	if strings.Contains(platformDoc, `in "os/arch" or "os/arch/variant" form`) {
		t.Errorf("InspectInfo.Platform godoc must not promise a full platform triple:\n%s", platformDoc)
	}
}

func TestWaitStrategyTimeoutDocsIncludeDefaults(t *testing.T) {
	// Leaf strategies share the 60s startup default. The poll default is
	// 100ms except ForExec; composites are unbounded by default.
	leafPollDefaults := map[string]string{
		"ExecStrategy":        "250ms",
		"ExitStrategy":        "100ms",
		"FuncStrategy":        "100ms",
		"HealthcheckStrategy": "100ms",
		"HTTPStrategy":        "100ms",
		"LogStrategy":         "100ms",
		"HostPortStrategy":    "100ms",
		"SQLStrategy":         "100ms",
	}
	startupSeen := map[string]bool{}
	pollSeen := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join(repositoryRoot(t), "wait"))
	if err != nil {
		t.Fatalf("read wait directory: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file := parseGoFile(t, filepath.ToSlash(filepath.Join("wait", name)))
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			recv := receiverName(fn.Recv.List[0].Type)
			doc := ""
			if fn.Doc != nil {
				doc = fn.Doc.Text()
			}
			switch fn.Name.Name {
			case "WithStartupTimeout":
				if recv == "AllStrategy" || recv == "AnyStrategy" {
					if !strings.Contains(strings.ToLower(doc), "unbounded") {
						t.Errorf("%s.WithStartupTimeout godoc must state that the composite is unbounded by default:\n%s", recv, doc)
					}
					continue
				}
				if _, ok := leafPollDefaults[recv]; !ok {
					continue
				}
				startupSeen[recv] = true
				if !strings.Contains(doc, "60s") {
					t.Errorf("%s.WithStartupTimeout godoc must state the 60s default:\n%s", recv, doc)
				}
			case "WithPollInterval":
				want, ok := leafPollDefaults[recv]
				if !ok {
					continue
				}
				pollSeen[recv] = true
				if !strings.Contains(doc, want) {
					t.Errorf("%s.WithPollInterval godoc must state the %s default:\n%s", recv, want, doc)
				}
			}
		}
	}
	for recv := range leafPollDefaults {
		if !startupSeen[recv] {
			t.Errorf("%s.WithStartupTimeout was not found in wait", recv)
		}
		if !pollSeen[recv] {
			t.Errorf("%s.WithPollInterval was not found in wait", recv)
		}
	}
}

func parseGoFile(t *testing.T, name string) *ast.File {
	t.Helper()
	path := filepath.Join(repositoryRoot(t), filepath.FromSlash(name))
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return file
}

func funcDoc(file *ast.File, name string) string {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && fn.Name.Name == name && fn.Doc != nil {
			return fn.Doc.Text()
		}
	}
	return ""
}

func methodDoc(file *ast.File, recv, name string) string {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 || fn.Name.Name != name {
			continue
		}
		if receiverName(fn.Recv.List[0].Type) == recv && fn.Doc != nil {
			return fn.Doc.Text()
		}
	}
	return ""
}

func receiverName(expr ast.Expr) string {
	switch typ := expr.(type) {
	case *ast.StarExpr:
		return receiverName(typ.X)
	case *ast.Ident:
		return typ.Name
	case *ast.IndexExpr:
		return receiverName(typ.X)
	case *ast.IndexListExpr:
		return receiverName(typ.X)
	default:
		return ""
	}
}

func valueDoc(file *ast.File, name string) string {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			switch typed := spec.(type) {
			case *ast.TypeSpec:
				if typed.Name.Name != name {
					continue
				}
				if typed.Doc != nil {
					return typed.Doc.Text()
				}
				if len(gen.Specs) == 1 && gen.Doc != nil {
					return gen.Doc.Text()
				}
			case *ast.ValueSpec:
				for _, ident := range typed.Names {
					if ident.Name != name {
						continue
					}
					if typed.Doc != nil {
						return typed.Doc.Text()
					}
					if len(gen.Specs) == 1 && gen.Doc != nil {
						return gen.Doc.Text()
					}
					return ""
				}
			}
		}
	}
	return ""
}

func staleLimitationPattern(line string) string {
	for _, pattern := range staleLimitationPatterns {
		if pattern.re.MatchString(line) {
			return pattern.name
		}
	}
	return ""
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}
