package controlplane

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRepoIndexPinsGoAndCSource(t *testing.T) {
	root := t.TempDir()
	w := workspace{repo: root, hooks: filepath.Join(root, "no-hooks")}
	ctx := context.Background()
	git := func(args ...string) string {
		t.Helper()
		result, err := gitResult(w.git(ctx, root, args...))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(result))
	}
	git("init", "-q")
	git("config", "user.name", "Index Test")
	git("config", "user.email", "index@example.test")
	write := func(name, text string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("core.go", `package core
import "fmt"
type Box[T any] struct{ value T }
func (b *Box[T]) Value() T { return b.read() }
func (b *Box[T]) read() T { return b.value }
func helper[T any](v T) string { return fmt.Sprint(v) }
`)
	write("core_test.go", `package core
import "testing"
func TestHelper(t *testing.T) {
    helper[int](14)
    helper := func(int) string { return "PRIVATE_LITERAL" }
    helper(8)
}
`)
	write("include/api.h", `#pragma once
#include <stdint.h>
typedef struct Payload { int value; } Payload;
int entry(void);
`)
	write("src/api.c", `#include "api.h"
#define INCREMENT(n) ((n) + 1)
static int hidden_inside_file(void) { return 1; }
int entry(void) {
    const char *literal = "not_a_call()";
    /* comments_are_not_calls(); */
    return hidden_inside_file();
}
`)
	write("tests/api_test.c", `#include "api.h"
static void test_entry(void) { entry(); only_in_source(); }
static int unrelated(void) { return hidden_inside_file(); }
`)
	write("unapproved.go", "package core\nfunc secretUnapprovedFunction() {}\n")
	git("add", ".")
	git("commit", "-qm", "commit fixture")
	commit := git("rev-parse", "HEAD")
	write("core.go", "package core\nfunc dirtyWorkingTreeFunction() {}\n")
	paths := []string{"core_test.go", "src/api.c", "tests/api_test.c", "core.go", "include/api.h", "src/api.c"}
	index, err := buildRepoIndex(ctx, w, commit, paths)
	if err != nil {
		t.Fatal(err)
	}
	if index.Schema != 1 || index.Commit != commit || len(index.Files) != 5 || index.Truncated {
		t.Fatalf("unexpected index header: %#v", index)
	}
	files := make(map[string]repoIndexFile)
	for _, file := range index.Files {
		if file.Partial || len(file.SHA256) != 64 {
			t.Fatalf("complete files need a content hash: %#v", file)
		}
		files[file.Path] = file
	}
	if !hasIndexSymbol(files["core.go"], "Box", "struct") || !hasIndexSymbol(files["core.go"], "Box.Value", "function") ||
		!hasIndexSymbol(files["include/api.h"], "Payload", "struct") ||
		!hasIndexSymbol(files["include/api.h"], "entry", "function_declaration") ||
		!hasIndexSymbol(files["src/api.c"], "INCREMENT", "macro") {
		t.Fatalf("missing Go or C declarations: %#v", files)
	}
	if deps := files["src/api.c"].Dependencies; len(deps) != 1 || deps[0].Target != "include/api.h" {
		t.Fatalf("quoted C dependency did not map to the approved header: %#v", deps)
	}
	var linkedHelper, unresolvedShadow, methodLink, staticLocal, staticForeign bool
	for _, call := range index.Calls {
		linkedHelper = linkedHelper || call.Caller.Name == "TestHelper" && call.Callee == "helper" && call.Target != nil
		unresolvedShadow = unresolvedShadow || call.Caller.Name == "TestHelper" && call.Callee == "helper" && call.Target == nil
		methodLink = methodLink || call.Caller.Name == "Box.Value" && call.Target != nil && call.Target.Name == "Box.read"
		staticLocal = staticLocal || call.Caller.Name == "entry" && call.Target != nil && call.Target.Name == "hidden_inside_file"
		staticForeign = staticForeign || call.Caller.Name == "unrelated" && call.Callee == "hidden_inside_file" && call.Target != nil
	}
	if !linkedHelper || !unresolvedShadow || !methodLink || !staticLocal || staticForeign {
		t.Fatalf("bad call links: %#v", index.Calls)
	}
	if len(index.Tests) != 2 || len(index.Tests[0].Targets) != 1 || index.Tests[0].Targets[0].Name != "helper" ||
		len(index.Tests[1].Targets) != 1 || index.Tests[1].Targets[0].Name != "entry" {
		t.Fatalf("test mapping needs distinct visible targets: %#v", index.Tests)
	}
	encoded, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"dirtyWorkingTreeFunction", "secretUnapprovedFunction", "comments_are_not_calls", "not_a_call", "PRIVATE_LITERAL"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("index exposed out-of-scope or non-code content %q", private)
		}
	}
	repeated, err := buildRepoIndex(ctx, w, commit, []string{"include/api.h", "src/api.c", "core.go", "tests/api_test.c", "core_test.go"})
	if err != nil || !reflect.DeepEqual(repeated, index) {
		t.Fatalf("index was not deterministic: %v", err)
	}
	for _, invalid := range []struct{ commit, path string }{{"HEAD", "core.go"}, {commit, "../core.go"}, {commit, "missing.c"}} {
		if _, err := buildRepoIndex(ctx, w, invalid.commit, []string{invalid.path}); err == nil {
			t.Fatalf("accepted invalid input: %#v", invalid)
		}
	}
	// A Git blob with a symlink mode does not weaken the editable file boundary.
	command := w.git(ctx, root, "hash-object", "-w", "--stdin")
	command.Stdin = strings.NewReader("core.go")
	object, err := gitResult(command)
	if err != nil {
		t.Fatal(err)
	}
	git("update-index", "--add", "--cacheinfo", "120000,"+strings.TrimSpace(string(object))+",link.go")
	git("commit", "-qm", "symlink object fixture")
	if _, err := buildRepoIndex(ctx, w, git("rev-parse", "HEAD"), []string{"link.go"}); err == nil {
		t.Fatal("accepted a Git symlink")
	}
}

func TestRepoIndexBoundsAndActualRepository(t *testing.T) {
	b := repoIndexBuilder{}
	file := repoIndexFile{Path: "dense.go", Language: "go"}
	b.indexGo(&file, []byte("package tiny\nfunc dense(){\n"+strings.Repeat("external()\n", maxIndexedCalls+6)+"}\n"))
	if len(b.index.Calls) != maxIndexedCalls || !b.index.Truncated || !file.Partial {
		t.Fatal("index did not enforce the call budget")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	w := workspace{repo: root, hooks: t.TempDir()}
	commit, err := gitResult(w.git(ctx, root, "rev-parse", "--verify", "HEAD^{commit}"))
	if err != nil {
		t.Skip("actual-source smoke needs the real Git checkout")
	}
	index, err := buildRepoIndex(ctx, w, strings.TrimSpace(string(commit)), []string{"deployment/traffic.go", "deployment/traffic_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasIndexSymbol(index.Files[0], "Traffic", "struct") || len(index.Calls) < 50 || len(index.Tests) < 1 {
		t.Fatalf("real source did not produce a usable structure: %d calls, %d tests", len(index.Calls), len(index.Tests))
	}
}

func hasIndexSymbol(file repoIndexFile, name, kind string) bool {
	for _, symbol := range file.Symbols {
		if symbol.Name == name && symbol.Kind == kind && symbol.Line > 0 && symbol.EndLine >= symbol.Line {
			return true
		}
	}
	return false
}
