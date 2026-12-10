package controlplane

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxIndexedFiles   = 64
	maxIndexedBytes   = 1 << 20
	maxIndexedSymbols = 768
	maxIndexedCalls   = 1536
	maxIndexedImports = 256
	maxIndexedTests   = 128
	maxTestTargets    = 32
	maxIndexNameBytes = 192
)

type repoIndex struct {
	Schema    int             `json:"schema"`
	Commit    string          `json:"commit"`
	Files     []repoIndexFile `json:"files"`
	Calls     []repoIndexCall `json:"calls"`
	Tests     []repoIndexTest `json:"tests"`
	Truncated bool            `json:"truncated"`
}

type repoIndexFile struct {
	Path         string                `json:"path"`
	SHA256       string                `json:"sha256"`
	Language     string                `json:"language"`
	Package      string                `json:"package,omitempty"`
	Partial      bool                  `json:"partial,omitempty"`
	Symbols      []repoIndexSymbol     `json:"symbols"`
	Dependencies []repoIndexDependency `json:"dependencies"`
}

type repoIndexSymbol struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line,omitempty"`
	Scope   string `json:"scope,omitempty"`
}

type repoIndexLocation struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Line int    `json:"line"`
}

type repoIndexDependency struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Line   int    `json:"line"`
	Target string `json:"target_file,omitempty"`
}

type repoIndexCall struct {
	Caller repoIndexLocation  `json:"caller"`
	Callee string             `json:"callee"`
	Line   int                `json:"line"`
	Target *repoIndexLocation `json:"target,omitempty"`
	lookup string
}

type repoIndexTest struct {
	Test    repoIndexLocation   `json:"test"`
	Targets []repoIndexLocation `json:"targets"`
}

type repoIndexBuilder struct {
	index        repoIndex
	symbols      int
	dependencies int
}

// buildRepoIndex only opens the caller's explicit file allowlist, at exactly
// the pinned commit. It does not read the working tree, resolve imports over
// the network, preprocess C, or execute repository code. Call targets are
// syntactic links when a visible definition is unambiguous.
func buildRepoIndex(ctx context.Context, w workspace, commit string, paths []string) (repoIndex, error) {
	if !commitID.MatchString(commit) || len(paths) > maxIndexedFiles {
		return repoIndex{}, fmt.Errorf("source index requires a full commit ID and at most %d source files", maxIndexedFiles)
	}
	resolved, err := gitResult(w.git(ctx, w.repo, "rev-parse", "--verify", commit+"^{commit}"))
	if err != nil || strings.TrimSpace(string(resolved)) != commit {
		return repoIndex{}, fmt.Errorf("source index commit is unavailable or is not a commit: %s", commit)
	}
	ordered := append([]string(nil), paths...)
	sort.Strings(ordered)
	b := repoIndexBuilder{index: repoIndex{Schema: 1, Commit: commit, Files: []repoIndexFile{}, Calls: []repoIndexCall{}, Tests: []repoIndexTest{}}}
	var bytesRead int
	for i, name := range ordered {
		if err := ctx.Err(); err != nil {
			return repoIndex{}, err
		}
		ext := path.Ext(name)
		if !cleanRepoPath(name) || !validIndexName(name) || (ext != ".go" && ext != ".c" && ext != ".h") {
			return repoIndex{}, fmt.Errorf("invalid source index path: %q", name)
		}
		if i > 0 && ordered[i-1] == name {
			continue
		}
		if bytesRead >= maxIndexedBytes {
			b.index.Truncated = true
			break
		}
		data, err := w.baselineSource(ctx, commit, name)
		if err != nil {
			return repoIndex{}, fmt.Errorf("source index %q: %w", name, err)
		}
		bytesRead += len(data)
		file := repoIndexFile{Path: name, SHA256: sourceDigest(data), Language: "c11", Symbols: []repoIndexSymbol{}, Dependencies: []repoIndexDependency{}}
		if ext == ".go" {
			file.Language = "go"
		}
		if bytesRead > maxIndexedBytes {
			file.Partial, b.index.Truncated = true, true
		} else if ext == ".go" {
			b.indexGo(&file, data)
		} else {
			b.indexC(&file, string(data))
		}
		b.index.Files = append(b.index.Files, file)
	}
	b.link()
	return b.index, nil
}

func validIndexName(value string) bool {
	return value != "" && len(value) <= maxIndexNameBytes && utf8.ValidString(value) &&
		strings.IndexFunc(value, unicode.IsControl) == -1
}

func (b *repoIndexBuilder) symbol(file *repoIndexFile, name, kind string, line, end int) {
	if !validIndexName(name) || b.symbols >= maxIndexedSymbols {
		file.Partial, b.index.Truncated = true, true
		return
	}
	file.Symbols = append(file.Symbols, repoIndexSymbol{Name: name, Kind: kind, Line: line, EndLine: end})
	b.symbols++
}

func (b *repoIndexBuilder) dependency(file *repoIndexFile, name, kind string, line int) {
	if !validIndexName(name) || b.dependencies >= maxIndexedImports {
		file.Partial, b.index.Truncated = true, true
		return
	}
	file.Dependencies = append(file.Dependencies, repoIndexDependency{Path: name, Kind: kind, Line: line})
	b.dependencies++
}

func (b *repoIndexBuilder) call(file *repoIndexFile, caller repoIndexLocation, name, lookup string, line int) {
	if !validIndexName(name) || len(b.index.Calls) >= maxIndexedCalls {
		file.Partial, b.index.Truncated = true, true
		return
	}
	b.index.Calls = append(b.index.Calls, repoIndexCall{Caller: caller, Callee: name, Line: line, lookup: lookup})
}

func (b *repoIndexBuilder) indexGo(file *repoIndexFile, data []byte) {
	positions := token.NewFileSet()
	tree, err := parser.ParseFile(positions, file.Path, data, parser.AllErrors)
	file.Partial = err != nil
	if tree == nil || tree.Name == nil {
		return
	}
	file.Package = tree.Name.Name
	if !validIndexName(file.Package) {
		file.Package = ""
		file.Partial, b.index.Truncated = true, true
	}
	line := func(p token.Pos) int { return positions.PositionFor(p, false).Line }
	for _, item := range tree.Imports {
		if value, err := strconv.Unquote(item.Path.Value); err == nil {
			b.dependency(file, value, "import", line(item.Pos()))
		}
	}
	for _, declaration := range tree.Decls {
		switch decl := declaration.(type) {
		case *ast.FuncDecl:
			receiver, receiverVar := "", ""
			if decl.Recv != nil && len(decl.Recv.List) == 1 {
				field := decl.Recv.List[0]
				receiver, _ = goIndexName(field.Type)
				if len(field.Names) == 1 {
					receiverVar = field.Names[0].Name
				}
			}
			name := decl.Name.Name
			if receiver != "" {
				name = receiver + "." + name
			}
			kind := "function"
			if decl.Body == nil {
				kind = "function_declaration"
			}
			b.symbol(file, name, kind, line(decl.Name.Pos()), line(decl.End()))
			if decl.Body == nil || !validIndexName(name) {
				continue
			}
			caller := repoIndexLocation{file.Path, name, line(decl.Name.Pos())}
			ast.Inspect(decl.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				name, expression := goIndexName(call.Fun)
				lookup := ""
				switch target := expression.(type) {
				case *ast.Ident:
					if target.Obj == nil || target.Obj.Kind == ast.Fun {
						lookup = name
					}
				case *ast.SelectorExpr:
					if ident, ok := target.X.(*ast.Ident); ok && receiver != "" && ident.Name == receiverVar &&
						len(decl.Recv.List[0].Names) == 1 && ident.Obj == decl.Recv.List[0].Names[0].Obj {
						lookup = receiver + "." + target.Sel.Name
					}
				}
				if name != "" {
					b.call(file, caller, name, lookup, line(call.Pos()))
				}
				return true
			})
		case *ast.GenDecl:
			for _, raw := range decl.Specs {
				switch spec := raw.(type) {
				case *ast.TypeSpec:
					kind := "type"
					switch spec.Type.(type) {
					case *ast.StructType:
						kind = "struct"
					case *ast.InterfaceType:
						kind = "interface"
					}
					b.symbol(file, spec.Name.Name, kind, line(spec.Name.Pos()), line(spec.End()))
				case *ast.ValueSpec:
					for _, identifier := range spec.Names {
						b.symbol(file, identifier.Name, decl.Tok.String(), line(identifier.Pos()), line(spec.End()))
					}
				}
			}
		}
	}
}

func goIndexName(expression ast.Expr) (string, ast.Expr) {
	for {
		switch value := expression.(type) {
		case *ast.ParenExpr:
			expression = value.X
		case *ast.IndexExpr:
			expression = value.X
		case *ast.IndexListExpr:
			expression = value.X
		case *ast.StarExpr:
			expression = value.X
		case *ast.Ident:
			return value.Name, value
		case *ast.SelectorExpr:
			if base, ok := value.X.(*ast.Ident); ok {
				return base.Name + "." + value.Sel.Name, value
			}
			return value.Sel.Name, value
		default:
			return "", nil
		}
	}
}

func (b *repoIndexBuilder) link() {
	groups := make(map[string]string)
	definitions := make(map[string][]repoIndexLocation)
	staticDefinitions := make(map[string][]repoIndexLocation)
	for i := range b.index.Files {
		file := &b.index.Files[i]
		group := "c11:"
		if file.Language == "go" {
			group = "go:" + path.Dir(file.Path) + ":" + file.Package + ":"
		}
		groups[file.Path] = group
		for _, symbol := range file.Symbols {
			if symbol.Kind != "function" {
				continue
			}
			location := repoIndexLocation{file.Path, symbol.Name, symbol.Line}
			if symbol.Scope == "file" {
				key := file.Path + ":" + symbol.Name
				staticDefinitions[key] = append(staticDefinitions[key], location)
			} else {
				key := group + symbol.Name
				definitions[key] = append(definitions[key], location)
			}
			if isIndexedTest(file, symbol.Name) {
				if len(b.index.Tests) >= maxIndexedTests {
					b.index.Truncated = true
					continue
				}
				b.index.Tests = append(b.index.Tests, repoIndexTest{location, []repoIndexLocation{}})
			}
		}
		for j := range file.Dependencies {
			dep := &file.Dependencies[j]
			if dep.Kind != "include_local" {
				continue
			}
			relative := path.Join(path.Dir(file.Path), dep.Path)
			var suffix string
			matches := 0
			for _, other := range b.index.Files {
				if other.Path == relative {
					dep.Target = other.Path
					break
				}
				if cleanRepoPath(dep.Path) && strings.HasSuffix("/"+other.Path, "/"+dep.Path) {
					matches++
					suffix = other.Path
				}
			}
			if dep.Target == "" && matches == 1 {
				dep.Target = suffix
			}
		}
	}
	tests := make(map[repoIndexLocation]int, len(b.index.Tests))
	for i, test := range b.index.Tests {
		tests[test.Test] = i
	}
	for i := range b.index.Calls {
		call := &b.index.Calls[i]
		if call.lookup == "" {
			continue
		}
		candidates := staticDefinitions[call.Caller.Path+":"+call.lookup]
		if len(candidates) == 0 {
			candidates = definitions[groups[call.Caller.Path]+call.lookup]
		}
		if len(candidates) != 1 {
			continue
		}
		call.Target = &candidates[0]
		j, isTest := tests[call.Caller]
		if !isTest || *call.Target == call.Caller {
			continue
		}
		mapped := &b.index.Tests[j].Targets
		if !containsRepoLocation(*mapped, *call.Target) {
			if len(*mapped) == maxTestTargets {
				b.index.Truncated = true
				continue
			}
			*mapped = append(*mapped, *call.Target)
		}
	}
}

func containsRepoLocation(locations []repoIndexLocation, target repoIndexLocation) bool {
	for _, location := range locations {
		if location == target {
			return true
		}
	}
	return false
}

func isIndexedTest(file *repoIndexFile, name string) bool {
	base := path.Base(file.Path)
	if file.Language == "c11" {
		testFile := strings.HasPrefix(file.Path, "tests/") || strings.Contains(file.Path, "/tests/") ||
			strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.c")
		return testFile && (strings.HasPrefix(name, "test_") || strings.HasPrefix(name, "Test"))
	}
	if !strings.HasSuffix(base, "_test.go") || strings.Contains(name, ".") {
		return false
	}
	for _, prefix := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			r, _ := utf8.DecodeRuneInString(rest)
			return !unicode.IsLower(r)
		}
	}
	return false
}

// The C index handles ordinary C11 declarations and direct call syntax.
// Preprocessor branches remain visible; ambiguous definitions stay unlinked.
type cIndexToken struct {
	text string
	line int
}

func cIndexIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func cIndexIdentPart(c byte) bool { return cIndexIdentStart(c) || c >= '0' && c <= '9' }

func cIndexIdent(s string) bool { return len(s) != 0 && cIndexIdentStart(s[0]) }

func cIndexReserved(word string) bool {
	switch word {
	case "if", "else", "while", "for", "do", "switch", "case", "default", "return", "sizeof", "_Alignof", "_Alignas",
		"_Generic", "_Static_assert", "_Atomic", "int", "char", "float", "double", "unsigned", "signed", "void",
		"long", "short", "const", "volatile", "restrict", "struct", "union", "enum", "typedef", "static", "extern",
		"_Bool", "__attribute__", "__declspec", "asm", "__asm__":
		return true
	default:
		return false
	}
}

func (b *repoIndexBuilder) cDirective(file *repoIndexFile, raw string, line int) {
	text := strings.TrimSpace(raw[1:])
	end := 0
	for end < len(text) && cIndexIdentPart(text[end]) {
		end++
	}
	rest := strings.TrimSpace(text[end:])
	switch text[:end] {
	case "include":
		if len(rest) < 3 {
			return
		}
		kind, finish := "include_local", byte('"')
		if rest[0] == '<' {
			kind, finish = "include_system", '>'
		} else if rest[0] != '"' {
			return
		}
		if end := strings.IndexByte(rest[1:], finish); end > 0 {
			b.dependency(file, rest[1:1+end], kind, line)
		}
	case "define":
		if rest != "" && cIndexIdentStart(rest[0]) {
			end := 1
			for end < len(rest) && cIndexIdentPart(rest[end]) {
				end++
			}
			b.symbol(file, rest[:end], "macro", line, line)
		}
	}
}

func (b *repoIndexBuilder) cTokens(file *repoIndexFile, source string) []cIndexToken {
	const tokenLimit = 96 << 10
	var tokens []cIndexToken
	line, leading := 1, true
	for i := 0; i < len(source); {
		if len(tokens) == tokenLimit {
			file.Partial, b.index.Truncated = true, true
			break
		}
		start, startLine := i, line
		c := source[i]
		i++
		switch {
		case c == '\n':
			line++
			leading = true
		case c == ' ' || c == '\t' || c == '\r' || c == '\v' || c == '\f':
		case c == '/' && i < len(source) && source[i] == '/':
			for i < len(source) && source[i] != '\n' {
				i++
			}
		case c == '/' && i < len(source) && source[i] == '*':
			i++
			end := strings.Index(source[i:], "*/")
			if end < 0 {
				file.Partial = true
				return tokens
			}
			if n := strings.Count(source[i:i+end], "\n"); n > 0 {
				line += n
				leading = true
			}
			i += end + 2
		case c == '#' && leading:
			for {
				end := strings.IndexByte(source[i:], '\n')
				if end < 0 {
					i = len(source)
					break
				}
				i += end
				if !strings.HasSuffix(strings.TrimSuffix(source[start:i], "\r"), "\\") {
					break
				}
				i++
				line++
			}
			b.cDirective(file, source[start:i], startLine)
		case c == '"' || c == '\'':
			for i < len(source) {
				next := source[i]
				i++
				if next == c {
					break
				}
				if next == '\\' && i < len(source) {
					if source[i] == '\r' && i+1 < len(source) && source[i+1] == '\n' {
						i++
					}
					next = source[i]
					i++
				}
				if next == '\n' {
					line++
				}
			}
			tokens = append(tokens, cIndexToken{"\"\"", startLine})
			leading = false
		default:
			if cIndexIdentPart(c) {
				for i < len(source) && cIndexIdentPart(source[i]) {
					i++
				}
			} else if c == '-' && i < len(source) && source[i] == '>' {
				i++
			}
			tokens = append(tokens, cIndexToken{source[start:i], startLine})
			leading = false
		}
	}
	return tokens
}

func cIndexPairs(tokens []cIndexToken) ([]int, bool) {
	pairs := make([]int, len(tokens))
	var stack []int
	partial := false
	for i, item := range tokens {
		pairs[i] = -1
		switch item.text {
		case "(", "{", "[":
			stack = append(stack, i)
		case ")", "}", "]":
			if len(stack) == 0 {
				partial = true
				continue
			}
			start := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if strings.Index("({[", tokens[start].text) != strings.Index(")}]", item.text) {
				partial = true
				continue
			}
			pairs[start], pairs[i] = i, start
		}
	}
	return pairs, partial || len(stack) != 0
}

func cIndexFunction(tokens []cIndexToken, pairs []int, start, end int) int {
	name := -1
	for i := start; i < end; i++ {
		switch tokens[i].text {
		case "=", "typedef", "{":
			return -1
		case "(":
			if pairs[i] > i && pairs[i] < end {
				if i > start && cIndexIdent(tokens[i-1].text) && !cIndexReserved(tokens[i-1].text) && tokens[i+1].text != "*" {
					name = i - 1
				}
				i = pairs[i]
			}
		}
	}
	return name
}

func (b *repoIndexBuilder) indexC(file *repoIndexFile, data string) {
	tokens := b.cTokens(file, data)
	pairs, partial := cIndexPairs(tokens)
	file.Partial = file.Partial || partial
	start := 0
	for i, item := range tokens {
		if i < start {
			continue
		}
		switch item.text {
		case "{":
			if pairs[i] < 0 {
				return
			}
			end := pairs[i]
			if name := cIndexFunction(tokens, pairs, start, i); name >= 0 {
				previous := len(file.Symbols)
				b.symbol(file, tokens[name].text, "function", tokens[name].line, tokens[end].line)
				if len(file.Symbols) > previous {
					for _, part := range tokens[start:name] {
						if part.text == "static" {
							file.Symbols[previous].Scope = "file"
							break
						}
					}
				}
				caller := repoIndexLocation{file.Path, tokens[name].text, tokens[name].line}
				for j := i + 1; j+1 < end; j++ {
					name := tokens[j].text
					if tokens[j+1].text == "(" && cIndexIdent(name) && !cIndexReserved(name) {
						lookup := name
						if tokens[j-1].text == "." || tokens[j-1].text == "->" {
							lookup = ""
						}
						b.call(file, caller, name, lookup, tokens[j].line)
					}
				}
				start = end + 1
			} else {
				if i >= start+2 && cIndexIdent(tokens[i-1].text) &&
					(tokens[i-2].text == "struct" || tokens[i-2].text == "union" || tokens[i-2].text == "enum") {
					b.symbol(file, tokens[i-1].text, tokens[i-2].text, tokens[i-1].line, tokens[end].line)
				}
				// Do not consume the subsequent alias/semicolon of a typedef.
				if tokens[start].text == "typedef" && end+1 < len(tokens) && cIndexIdent(tokens[end+1].text) {
					b.symbol(file, tokens[end+1].text, "typedef", tokens[end+1].line, tokens[end+1].line)
				}
				start = end + 1
			}
		case ";":
			if name := cIndexFunction(tokens, pairs, start, i); name >= 0 {
				b.symbol(file, tokens[name].text, "function_declaration", tokens[name].line, item.line)
			} else if tokens[start].text == "typedef" && i > start+1 && cIndexIdent(tokens[i-1].text) {
				b.symbol(file, tokens[i-1].text, "typedef", tokens[i-1].line, item.line)
			}
			start = i + 1
		}
	}
}
