package fritz_test

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fritz/internal/agent"
	"fritz/internal/expansion"
	"fritz/internal/model"
	"fritz/internal/observe"
	"fritz/internal/protocol/agui"
	"fritz/internal/protocol/aisdk"
	"fritz/internal/protocol/sse"
	"fritz/internal/redact"
	"fritz/internal/tool"
	"fritz/pkg/memorypalace"
	mpsqlite "fritz/pkg/memorypalace/sqlite"
)

// TestGuardrailNoHTTPDefaultClient enforces that production Go files under cmd/,
// internal/, and pkg/ never invoke http.Get/Post/Head or use http.DefaultClient
// (other than defensive equality checks `== http.DefaultClient` that replace it
// with a bounded client).
func TestGuardrailNoHTTPDefaultClient(t *testing.T) {
	roots := []string{"cmd", "internal", "pkg"}
	fset := token.NewFileSet()

	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}

			allowedDefaultClient := map[*ast.SelectorExpr]bool{}
			ast.Inspect(file, func(n ast.Node) bool {
				bin, ok := n.(*ast.BinaryExpr)
				if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
					return true
				}
				for _, side := range []ast.Expr{bin.X, bin.Y} {
					if sel, ok := side.(*ast.SelectorExpr); ok {
						allowedDefaultClient[sel] = true
					}
				}
				return true
			})

			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok || ident.Name != "http" {
					return true
				}
				switch sel.Sel.Name {
				case "Get", "Post", "PostForm", "Head":
					pos := fset.Position(sel.Pos())
					t.Errorf("%s:%d: forbidden bare http.%s call (use internal/httpx or bounded http.Client)", pos.Filename, pos.Line, sel.Sel.Name)
				case "DefaultClient":
					if !allowedDefaultClient[sel] {
						pos := fset.Position(sel.Pos())
						t.Errorf("%s:%d: forbidden http.DefaultClient usage (use internal/httpx or bounded http.Client)", pos.Filename, pos.Line)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
}

// TestGuardrailBuildTagAndParityScriptAlignment ensures Makefile, flake.nix,
// and CI stay aligned on -tags=sqlite_fts5 and Python parity validators declare
// PEP 723 script metadata.
func TestGuardrailBuildTagAndParityScriptAlignment(t *testing.T) {
	for _, file := range []string{"Makefile", "flake.nix", ".github/workflows/ci.yml"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if !strings.Contains(string(data), "sqlite_fts5") {
			t.Errorf("%s is missing sqlite_fts5 build tag alignment", file)
		}
	}

	validators, err := filepath.Glob("scripts/validate_*.py")
	if err != nil {
		t.Fatal(err)
	}
	if len(validators) == 0 {
		t.Fatal("expected parity validator scripts under scripts/")
	}
	for _, script := range validators {
		data, err := os.ReadFile(script)
		if err != nil {
			t.Fatalf("read %s: %v", script, err)
		}
		if !strings.Contains(string(data), "# /// script") {
			t.Errorf("%s is missing PEP 723 inline script metadata (# /// script)", script)
		}
	}
}

// TestGuardrailSecretRedactionCanary ensures a registered secret canary never
// leaks through protocol encoders or observe replay buffers.
func TestGuardrailSecretRedactionCanary(t *testing.T) {
	canary := "fritz_canary_secret_9f3c2a1b8e7d"
	t.Cleanup(func() {
		redact.Default().Reset()
	})

	scrubbedArgs := redact.ToolArgs("secret_set", map[string]any{
		"name":  "CANARY",
		"value": canary,
	})
	if scrubbedArgs["value"] == canary {
		t.Fatal("secret_set value was not redacted by redact.ToolArgs")
	}

	events := []agent.Event{
		{Kind: agent.EventRunStarted, RunID: "run-canary"},
		{
			Kind:  agent.EventToolCallStarted,
			RunID: "run-canary",
			ToolCall: &tool.Call{
				ID:   "tc-1",
				Name: "secret_set",
				Args: map[string]any{"name": "CANARY", "value": canary},
			},
		},
		{
			Kind:  agent.EventToolCallCompleted,
			RunID: "run-canary",
			ToolResult: &tool.Result{
				CallID: "tc-1",
				Name:   "secret_set",
				Parts:  []tool.ContentPart{tool.TextPart("saved " + canary)},
			},
		},
		{Kind: agent.EventTextDelta, RunID: "run-canary", MessageID: "msg-1", TextDelta: "echo " + canary},
		{
			Kind:      agent.EventMessageCompleted,
			RunID:     "run-canary",
			MessageID: "msg-1",
			Message:   &model.Message{Role: model.ModelRole, Parts: []model.Part{{Text: "done " + canary}}},
		},
		{Kind: agent.EventRunFinished, RunID: "run-canary"},
	}

	var aguiBuf bytes.Buffer
	aguiEnc := agui.NewEncoder()
	var aisdkBuf bytes.Buffer
	aisdkEnc := aisdk.NewEncoder()
	hub := observe.NewHub(32, 8)
	hub.StartRun("run-canary", "store "+canary)

	for _, ev := range events {
		if err := aguiEnc.WriteEvent(&aguiBuf, ev); err != nil {
			t.Fatalf("agui WriteEvent: %v", err)
		}
		if err := aisdkEnc.WriteEvent(&aisdkBuf, ev); err != nil {
			t.Fatalf("aisdk WriteEvent: %v", err)
		}
		hub.Publish(ev)
	}
	hub.FinishSubscribers("run-canary")

	if strings.Contains(aguiBuf.String(), canary) {
		t.Fatalf("canary secret leaked into AG-UI stream:\n%s", aguiBuf.String())
	}
	if strings.Contains(aisdkBuf.String(), canary) {
		t.Fatalf("canary secret leaked into AI SDK stream:\n%s", aisdkBuf.String())
	}

	for _, run := range hub.ListRuns() {
		if strings.Contains(run.Prompt, canary) {
			t.Fatalf("canary secret leaked into observe RunInfo.Prompt: %+v", run)
		}
	}
	ch, cancel, ok := hub.Subscribe("run-canary")
	if !ok {
		t.Fatal("expected observe.Hub.Subscribe to succeed")
	}
	defer cancel()
	for ev := range ch {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), canary) {
			t.Fatalf("canary secret leaked into observe replay event: %s", raw)
		}
	}
}

// TestGuardrailWorkspaceAndExpansionInvariants verifies symlink confinement
// and @file expansion safety against emails and traversal tokens.
func TestGuardrailWorkspaceAndExpansionInvariants(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	targetOutside := filepath.Join(outside, "pwned.txt")

	linkPath := filepath.Join(root, "escape.txt")
	if err := os.Symlink(targetOutside, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	ops := tool.NewWorkspaceFileOperations(tool.WorkspaceConfig{
		Root: root,
	})
	if err := ops.WriteFile(linkPath, []byte("escaped"), 0o600); err == nil {
		t.Fatal("expected write through dangling symlink outside workspace to fail")
	}
	if _, err := os.Stat(targetOutside); !os.IsNotExist(err) {
		t.Fatalf("outside file should not exist, stat err=%v", err)
	}

	expanded, err := expansion.ExpandFilesInRoot("email alice@example.com or ping <@U12345>", root)
	if err != nil {
		t.Fatalf("ExpandFilesInRoot failed on email/mention: %v", err)
	}
	if expanded != "email alice@example.com or ping <@U12345>" {
		t.Fatalf("unexpected expansion mutation: %q", expanded)
	}
}

func FuzzExpandFiles(f *testing.F) {
	f.Add("hello alice@example.com")
	f.Add("ping <@U12345> @../../../etc/passwd")
	f.Add("@README.md @./sub/file.go")
	f.Add("@@ @/etc/shadow @scope/pkg")
	root := f.TempDir()
	_ = os.WriteFile(filepath.Join(root, "README.md"), []byte("ok"), 0o600)
	f.Fuzz(func(t *testing.T, input string) {
		_, _ = expansion.ExpandFilesInRoot(input, root)
	})
}

func FuzzSSERead(f *testing.F) {
	f.Add("data: hello\n\n")
	f.Add("event: ping\ndata: line1\ndata: line2\n\n")
	f.Add("data: partial-no-newline")
	f.Add(":comment\n\r\ndata: crlf\r\n\r\n")
	f.Fuzz(func(t *testing.T, raw string) {
		_ = sse.Read(strings.NewReader(raw), func(sse.Event) error { return nil })
	})
}

func FuzzMemoryPalaceFTS5Search(f *testing.F) {
	f.Add("foo-bar")
	f.Add("/internal/app/app.go")
	f.Add(`"unclosed quote AND NOT NEAR/3 () * ^`)
	f.Add("http://example.com:8080/path?x=1")

	dbPath := filepath.Join(f.TempDir(), "fuzz.db")
	adapter, err := mpsqlite.Open(dbPath)
	if err != nil {
		f.Fatalf("open sqlite adapter: %v", err)
	}
	if err := adapter.Migrate(context.Background()); err != nil {
		f.Fatalf("migrate sqlite adapter: %v", err)
	}
	f.Cleanup(func() { _ = adapter.Close() })

	f.Fuzz(func(t *testing.T, query string) {
		_, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
			Query: query,
			Limit: 5,
			Mode:  memorypalace.SearchModeKeyword,
		})
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "fts5") {
			t.Fatalf("FTS5 syntax error on query %q: %v", query, err)
		}
	})
}
