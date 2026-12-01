// Command harnessmetrics measures the shared test-harness surface and fails
// the build when it degrades.
//
// The three numbers are deliberately different things:
//
//   - support: bytes of top-level, non-test declarations (functions that are
//     not Test/Benchmark/Example/Fuzz, plus type declarations) in the shared
//     harness files (*harness*_test.go). Test bodies, table-driven data,
//     fixtures, golden files and benchmark cases are excluded by
//     construction. Target: 60 KiB; the ratchet baseline is the current size.
//   - assets: every byte of every *_test.go file. Reported only: test assets
//     have no hard cap.
//   - harnessFiles: every byte of the shared harness files. This is the
//     number the old 120 KiB report referred to; reported for continuity.
//   - construction: call sites of a slice constructor (audit.New, data.New, …)
//     in tests. Every site must carry a "// seam: <reason>" annotation on the
//     call line or the line above. An unannotated site is a duplicated
//     assembly pattern and fails; annotated sites are legitimate construction
//     seams and are reported (count and reasons) for review.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// supportCap is the target size limit of the shared harness surface.
	supportCap = 60 * 1024
	// supportBaseline is the measured support size of the ratchet. It may
	// only shrink; raise it in the same commit that removes harness code.
	//
	// M2 raised it once (spec D11 of the presentation milestone) while the
	// eighteen feature tickets added shared fixtures for views, comments, history,
	// restore, jobs, imports/exports, lookup, sharing and search. The milestone
	// close re-froze the measured size: 152,716 B rounded up to the next KiB.
	// Only a later commit that removes harness code may lower it further.
	supportBaseline = 153600
	// ctorExemptBaseline is the measured number of legitimate construction
	// seams. It may only shrink; raising it requires a review of the reason.
	//
	// The milestone close re-froze the measured number of legitimate construction
	// seams: 32, each carrying a "// seam:" annotation with the reason the shared
	// Stack cannot express it.
	//
	// Refactor ticket 04 (job run identity and lease) lowered it to 30: the lease
	// recovery case no longer builds two jobs.Service instances, because ownership
	// is a fact of the row and the workers of one pool carry distinct worker ids.
	ctorExemptBaseline = 30
)

// serviceConstructors are the packages whose New() assembles a slice.
var serviceConstructors = map[string]bool{
	"audit": true, "configsvc": true, "policy": true, "data": true,
	"records": true, "query": true, "views": true, "collab": true,
	"identity": true, "jobs": true, "io": true,
}

type site struct {
	pos    string
	reason string
}

func main() {
	report := flag.Bool("report", false, "print every metric and annotation without failing")
	flag.Parse()

	root, err := os.Getwd()
	if err != nil {
		fail("getwd: %v", err)
	}
	fset := token.NewFileSet()
	var support, assets, harnessFiles int
	var sites []site
	perPackage := map[string]int{}

	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata", ".scratch":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		assets += len(src)
		harness := strings.Contains(filepath.Base(path), "harness")
		if harness {
			harnessFiles += len(src)
		}
		file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		pkg := rel[:strings.LastIndex(rel, "/")]
		imports := packageImports(file)
		for _, decl := range file.Decls {
			if n := supportBytes(fset, src, decl); n > 0 && harness {
				support += n
				perPackage[pkg] += n
			}
		}
		sites = append(sites, findSites(fset, src, file, rel, imports)...)
		return nil
	})
	if err != nil {
		fail("scan: %v", err)
	}

	sort.Slice(sites, func(i, j int) bool { return sites[i].pos < sites[j].pos })
	var duplicates []site
	for _, s := range sites {
		if s.reason == "" {
			duplicates = append(duplicates, s)
		}
	}

	fmt.Printf("support=%d bytes (target=%d baseline=%d, cap met=%t)\n",
		support, supportCap, supportBaseline, support <= supportCap)
	fmt.Printf("harness files=%d bytes (reported only)\n", harnessFiles)
	fmt.Printf("test assets=%d bytes (reported only, no hard cap)\n", assets)
	fmt.Printf("construction sites=%d exempt=%d duplicates=%d (exempt baseline=%d)\n",
		len(sites), len(sites)-len(duplicates), len(duplicates), ctorExemptBaseline)

	if *report {
		pkgs := make([]string, 0, len(perPackage))
		for p := range perPackage {
			pkgs = append(pkgs, p)
		}
		sort.Strings(pkgs)
		for _, p := range pkgs {
			fmt.Printf("  support %7d  %s\n", perPackage[p], p)
		}
		for _, s := range sites {
			reason := s.reason
			if reason == "" {
				reason = "MISSING // seam: annotation"
			}
			fmt.Printf("  seam %s  %s\n", s.pos, reason)
		}
	}

	var problems []string
	// The 60 KiB figure is the target; the ratchet baseline is the binding
	// limit until the surface is small enough for the cap to bind.
	if support > supportCap && support <= supportBaseline {
		fmt.Printf("note: support code is above the 60 KiB target (%d > %d) but within the ratchet baseline\n", support, supportCap)
	}
	if support > supportBaseline {
		problems = append(problems, fmt.Sprintf("support code %d bytes exceeds the ratchet baseline %d", support, supportBaseline))
	}
	if len(sites) > ctorExemptBaseline {
		problems = append(problems, fmt.Sprintf("construction seams %d exceed the ratchet baseline %d", len(sites), ctorExemptBaseline))
	}
	for _, d := range duplicates {
		problems = append(problems, "duplicated assembly pattern without // seam: annotation at "+d.pos)
	}
	if len(problems) > 0 && !*report {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "FAIL:", p)
		}
		os.Exit(1)
	}
	fmt.Println("OK")
}

// packageImports maps the alias used in the file to the internal package name.
func packageImports(file *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, "\"")
		base := path[strings.LastIndex(path, "/")+1:]
		alias := base
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			alias = imp.Name.Name
		}
		out[alias] = base
	}
	return out
}

// supportBytes returns the byte length of a shared-harness declaration, or 0
// when the declaration is a test case, benchmark, or data fixture.
func supportBytes(fset *token.FileSet, src []byte, decl ast.Decl) int {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		name := d.Name.Name
		if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Benchmark") ||
			strings.HasPrefix(name, "Example") || strings.HasPrefix(name, "Fuzz") {
			return 0
		}
	case *ast.GenDecl:
		if d.Tok != token.TYPE {
			// var/const blocks carry table data, fixtures and golden values.
			return 0
		}
	default:
		return 0
	}
	start := fset.Position(decl.Pos()).Offset
	end := fset.Position(decl.End()).Offset
	if start < 0 || end > len(src) || start >= end {
		return 0
	}
	return end - start
}

// findSites collects slice-constructor calls and their seam annotation.
func findSites(fset *token.FileSet, src []byte, file *ast.File, rel string, imports map[string]string) []site {
	var out []site
	lines := strings.Split(string(src), "\n")
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "New" {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if !serviceConstructors[imports[id.Name]] {
			return true
		}
		p := fset.Position(call.Pos())
		line := p.Line
		reason := annotation(lines, line)
		out = append(out, site{
			pos:    fmt.Sprintf("%s:%d", rel, line),
			reason: reason,
		})
		return true
	})
	return out
}

// annotation reads the seam marker from the call line or the line above.
func annotation(lines []string, line int) string {
	const marker = "// seam:"
	for _, idx := range []int{line - 1, line - 2} {
		if idx < 0 || idx >= len(lines) {
			continue
		}
		text := lines[idx]
		if i := strings.Index(text, marker); i >= 0 {
			return strings.TrimSpace(text[i+len(marker):])
		}
	}
	return ""
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
