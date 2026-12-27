package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/aresowj/minao/"

var coreForbiddenImportPrefixes = []string{
	modulePrefix + "internal/backend",
	modulePrefix + "internal/integration",
	modulePrefix + "internal/app",
	modulePrefix + "internal/cli",
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above test directory")
		}
		dir = parent
	}
}

type productionFile struct {
	path string
	fset *token.FileSet
	ast  *ast.File
}

func productionFiles(t *testing.T, dir string) []productionFile {
	t.Helper()
	var out []productionFile
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		parsed, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", path, parseErr)
		}
		out = append(out, productionFile{path: path, fset: fset, ast: parsed})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	if len(out) == 0 {
		t.Fatalf("no production Go files found under %s", dir)
	}
	return out
}

func forbiddenImport(importPath string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if importPath == prefix || strings.HasPrefix(importPath, prefix+"/") {
			return true
		}
	}
	return false
}

func checkImports(t *testing.T, dir string, prefixes []string) {
	t.Helper()
	for _, file := range productionFiles(t, dir) {
		for _, spec := range file.ast.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("%s: invalid import literal %s: %v", file.path, spec.Path.Value, err)
			}
			if forbiddenImport(importPath, prefixes) {
				rel, _ := filepath.Rel(repositoryRoot(t), file.path)
				t.Errorf("%s imports forbidden package %q", filepath.ToSlash(rel), importPath)
			}
		}
	}
}

func TestCorePackagesDoNotImportConcreteAdaptersOrIntegrations(t *testing.T) {
	root := repositoryRoot(t)
	for _, pkg := range []string{"internal/review", "internal/engine", "internal/prompt", "internal/output"} {
		t.Run(pkg, func(t *testing.T) {
			checkImports(t, filepath.Join(root, filepath.FromSlash(pkg)), coreForbiddenImportPrefixes)
		})
	}
}

func TestWorkspaceDoesNotDependOnIntegrationsOrLaunchGH(t *testing.T) {
	root := repositoryRoot(t)
	workspaceDir := filepath.Join(root, "internal", "workspace")
	prefixes := append(append([]string(nil), coreForbiddenImportPrefixes...), "os/exec")
	checkImports(t, workspaceDir, prefixes)

	for _, file := range productionFiles(t, workspaceDir) {
		ast.Inspect(file.ast, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(literal.Value)
			if err != nil {
				return true
			}
			base := strings.ToLower(filepath.Base(value))
			if base == "gh" || base == "gh.exe" || strings.HasPrefix(strings.ToLower(value), "gh ") {
				rel, _ := filepath.Rel(root, file.path)
				position := file.fset.Position(literal.Pos())
				t.Errorf("%s:%d references gh command %q; workspace must not launch gh",
					filepath.ToSlash(rel), position.Line, value)
			}
			return true
		})
	}
}
