package repoctx

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type declaration struct {
	Name string
	Kind string
	Line int // 1-based
}

type fileDiff struct {
	addedLines  map[int]bool
	addedText   []string
	removedText []string
}

var (
	hunkHeaderRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	callRE       = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	identRE      = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}`)
	quotedKeyRE  = regexp.MustCompile(`["']([A-Za-z_][A-Za-z0-9_.-]*)["']`)
)

var keywordSet = map[string]bool{
	"break": true, "case": true, "catch": true, "chan": true, "class": true,
	"const": true, "continue": true, "default": true, "defer": true,
	"delete": true, "do": true, "else": true, "enum": true, "export": true,
	"extends": true, "false": true, "finally": true, "for": true,
	"from": true, "func": true, "function": true, "go": true, "goto": true,
	"if": true, "implements": true, "import": true, "in": true,
	"interface": true, "is": true, "let": true, "map": true, "match": true,
	"mod": true, "new": true, "nil": true, "not": true, "null": true,
	"or": true, "package": true, "private": true, "protected": true,
	"pub": true, "public": true, "range": true, "record": true,
	"return": true, "select": true, "static": true, "struct": true,
	"switch": true, "this": true, "throw": true, "trait": true,
	"true": true, "try": true, "type": true, "typeof": true, "undefined": true,
	"use": true, "var": true, "void": true, "while": true, "with": true,
	"yield": true, "async": true, "await": true, "def": true, "fn": true,
	"self": true, "super": true, "impl": true, "where": true,
	"string": true, "int": true, "bool": true, "byte": true, "error": true,
	"err": true, "ctx": true, "context": true, "append": true, "make": true,
	"len": true, "cap": true, "copy": true, "panic": true, "recover": true,
	"println": true, "printf": true, "fmt": true,
}

var commonTokenStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "into": true, "using": true, "when": true,
	"then": true, "than": true, "will": true, "should": true, "must": true,
	"value": true, "values": true, "name": true, "names": true, "data": true,
	"path": true, "paths": true, "file": true, "files": true, "line": true,
	"lines": true, "test": true, "tests": true, "code": true, "true": true,
	"false": true, "null": true, "none": true, "return": true, "func": true,
	"function": true, "type": true, "var": true, "const": true, "string": true,
	"error": true, "errors": true, "result": true, "review": true,
	"context": true, "config": true, "default": true, "input": true,
	"output": true, "source": true, "target": true, "change": true,
	"changes": true, "dirty": true, "base": true, "head": true,
}

func parseUnifiedDiff(diff string) map[string]fileDiff {
	out := make(map[string]fileDiff)
	current := ""
	inHunk := false
	newLine := 0
	oldRemaining := 0
	newRemaining := 0
	hunkCount := func(raw string) int {
		if raw == "" {
			return 1
		}
		n, err := strconv.Atoi(raw)
		if err != nil {
			return 0
		}
		return n
	}
	processHunkLine := func(line string) bool {
		if current == "" {
			return false
		}
		fd := out[current]
		if fd.addedLines == nil {
			fd.addedLines = make(map[int]bool)
		}
		switch {
		case strings.HasPrefix(line, "+"):
			fd.addedLines[newLine] = true
			fd.addedText = append(fd.addedText, line[1:])
			newLine++
			if newRemaining > 0 {
				newRemaining--
			}
		case strings.HasPrefix(line, "-"):
			fd.removedText = append(fd.removedText, line[1:])
			if oldRemaining > 0 {
				oldRemaining--
			}
		case strings.HasPrefix(line, "\\"):
		case strings.HasPrefix(line, " "):
			newLine++
			if oldRemaining > 0 {
				oldRemaining--
			}
			if newRemaining > 0 {
				newRemaining--
			}
		default:
			return false
		}
		out[current] = fd
		return true
	}
	for _, raw := range strings.Split(diff, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if inHunk && (oldRemaining > 0 || newRemaining > 0) {
			if !processHunkLine(line) {
				inHunk = false
			}
			continue
		}
		if strings.HasPrefix(line, "diff --git ") {
			current = ""
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p == "/dev/null" {
				current = ""
				continue
			}
			p = strings.TrimPrefix(p, "b/")
			if cleaned, ok := CleanPath(p); ok {
				current = cleaned
			} else {
				current = ""
			}
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			if current == "" {
				continue
			}
			match := hunkHeaderRE.FindStringSubmatch(line)
			if match == nil {
				inHunk = false
				continue
			}
			start, err := strconv.Atoi(match[3])
			if err != nil {
				inHunk = false
				continue
			}
			newLine = start
			oldRemaining = hunkCount(match[2])
			newRemaining = hunkCount(match[4])
			inHunk = true
			continue
		}
		if inHunk && !processHunkLine(line) {
			inHunk = false
		}
	}
	return out
}

func splitSourceLines(data []byte) []string {
	text := string(data)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func extractDeclarations(lines []string) []declaration {
	var out []declaration
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") || strings.HasPrefix(line, "#") {
			continue
		}
		decl, ok := declarationForLine(line)
		if !ok {
			continue
		}
		decl.Line = i + 1
		out = append(out, decl)
	}
	return out
}

func declarationForLine(line string) (declaration, bool) {
	// Go functions and methods, including leading export/visibility qualifiers.
	fields := strings.Fields(line)
	if len(fields) >= 2 {
		// Strip leading qualifiers.
		i := 0
		for i < len(fields) && isQualifier(fields[i]) {
			i++
		}
		if i < len(fields) {
			keyword := fields[i]
			rest := strings.TrimSpace(strings.TrimPrefix(line, strings.Join(fields[:i+1], " ")))
			switch keyword {
			case "func":
				rest = strings.TrimSpace(rest)
				if strings.HasPrefix(rest, "(") {
					if end := strings.Index(rest, ")"); end >= 0 {
						rest = strings.TrimSpace(rest[end+1:])
					}
				}
				name := leadingIdentifier(rest)
				if validSymbol(name) {
					return declaration{Name: name, Kind: "func"}, true
				}
			case "function":
				name := leadingIdentifier(strings.TrimPrefix(rest, "*"))
				if validSymbol(name) {
					return declaration{Name: name, Kind: "func"}, true
				}
			case "def", "fn", "class", "interface", "enum", "struct", "trait", "record", "mod", "module", "impl", "object":
				name := leadingIdentifier(strings.TrimPrefix(rest, "*"))
				if validSymbol(name) {
					return declaration{Name: name, Kind: keyword}, true
				}
			case "type":
				// For TypeScript "type Foo =" or Go "type Foo struct".
				rest = strings.TrimPrefix(rest, "*")
				name := leadingIdentifier(rest)
				if validSymbol(name) {
					return declaration{Name: name, Kind: keyword}, true
				}
			case "const", "var", "let":
				rest = strings.TrimSpace(rest)
				if strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "{") {
					return declaration{}, false
				}
				name := leadingIdentifier(rest)
				if validSymbol(name) {
					return declaration{Name: name, Kind: keyword}, true
				}
			}
		}
	}
	// TypeScript arrow/function assignment: const foo = (...) => or = function.
	if name, kind, ok := assignmentDeclaration(line); ok {
		return declaration{Name: name, Kind: kind}, true
	}
	return declaration{}, false
}

func isQualifier(token string) bool {
	switch strings.TrimSpace(token) {
	case "export", "default", "async", "abstract", "public", "private", "protected",
		"static", "final", "sealed", "override", "virtual", "inline", "extern",
		"unsafe", "synchronized", "open", "internal":
		return true
	}
	if strings.HasPrefix(token, "pub(") || token == "pub" {
		return true
	}
	return false
}

func assignmentDeclaration(line string) (name, kind string, ok bool) {
	trimmed := strings.TrimSpace(line)
	for _, prefix := range []string{"export ", "default "} {
		for strings.HasPrefix(trimmed, prefix) {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
	}
	for _, keyword := range []string{"const ", "let ", "var "} {
		if !strings.HasPrefix(trimmed, keyword) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, keyword))
		name := leadingIdentifier(rest)
		if !validSymbol(name) {
			return "", "", false
		}
		idx := strings.Index(rest, name)
		if idx < 0 {
			return "", "", false
		}
		after := strings.TrimSpace(rest[idx+len(name):])
		if strings.HasPrefix(after, "=") {
			rhs := strings.TrimSpace(strings.TrimPrefix(after, "="))
			if strings.Contains(rhs, "=>") || strings.HasPrefix(rhs, "function") || strings.HasPrefix(rhs, "async function") {
				return name, keyword, true
			}
		}
	}
	return "", "", false
}

func leadingIdentifier(value string) string {
	value = strings.TrimSpace(value)
	start := 0
	for start < len(value) {
		c := value[start]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$' {
			break
		}
		return ""
	}
	if start >= len(value) {
		return ""
	}
	end := start
	for end < len(value) {
		c := value[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' {
			end++
			continue
		}
		break
	}
	return value[start:end]
}

func validSymbol(name string) bool {
	return len(name) >= 3 && !keywordSet[strings.ToLower(name)]
}

func extractCallTokens(lines []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, line := range lines {
		matches := callRE.FindAllStringSubmatch(line, -1)
		for _, match := range matches {
			name := match[1]
			if !validSymbol(name) || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func extractLineTokens(lines []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(token string) {
		if !validSymbol(token) {
			return
		}
		if commonTokenStopwords[strings.ToLower(token)] {
			return
		}
		if seen[token] {
			return
		}
		seen[token] = true
		out = append(out, token)
	}
	for _, line := range lines {
		for _, match := range quotedKeyRE.FindAllStringSubmatch(line, -1) {
			add(match[1])
		}
		for _, match := range identRE.FindAllString(line, -1) {
			add(match)
		}
	}
	return out
}

func selectDeclarations(decls []declaration, addedLines map[int]bool, tokens []string, max int) []declaration {
	if len(decls) == 0 {
		return nil
	}
	tokenSet := make(map[string]bool, len(tokens))
	for _, token := range tokens {
		tokenSet[token] = true
	}
	selected := make(map[int]declaration)
	for _, decl := range decls {
		if addedLines[decl.Line] || tokenSet[decl.Name] {
			selected[decl.Line] = decl
		}
	}
	// Attribute added lines inside a function body to the nearest preceding
	// declaration so edits to an existing function still identify that symbol.
	for line := range addedLines {
		var best *declaration
		for i := range decls {
			if decls[i].Line <= line && (best == nil || decls[i].Line > best.Line) {
				best = &decls[i]
			}
		}
		if best != nil {
			selected[best.Line] = *best
		}
	}
	if len(selected) == 0 {
		for _, decl := range decls {
			selected[decl.Line] = decl
			if len(selected) >= max {
				break
			}
		}
	}
	out := make([]declaration, 0, len(selected))
	for _, decl := range decls {
		if _, ok := selected[decl.Line]; ok {
			out = append(out, decl)
			if len(out) >= max {
				break
			}
		}
	}
	return out
}

func definitionPattern(symbol string) *regexp.Regexp {
	n := regexp.QuoteMeta(symbol)
	pattern := `^\s*(?:(?:export|default|pub(?:\([^)]*\))?|public|private|protected|static|final|abstract|async|unsafe|sealed|override|virtual|inner|external)\s+)*(?:func\s+(?:\([^)]*\)\s*)?|fn\s+|def\s+|class\s+|interface\s+|enum\s+|type\s+|struct\s+|trait\s+|mod\s+|const\s+|var\s+|let\s+|function\s+|record\s+|module\s+|object\s+)` + n + `\b`
	return regexp.MustCompile(pattern)
}

func containsIdentifier(line, symbol string) bool {
	if symbol == "" || !strings.Contains(line, symbol) {
		return false
	}
	for offset := 0; offset < len(line); {
		idx := strings.Index(line[offset:], symbol)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(symbol)
		beforeOK := start == 0 || !isIdentByte(line[start-1])
		afterOK := end >= len(line) || !isIdentByte(line[end])
		if beforeOK && afterOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func isIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func validText(data []byte) bool {
	if len(data) == 0 || !utf8.Valid(data) {
		return false
	}
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
