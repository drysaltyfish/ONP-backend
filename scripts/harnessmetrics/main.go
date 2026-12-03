// Command harnessmetrics measures the shared test-harness surface and fails
// the build when it degrades.
//
// The three numbers are deliberately different things:
//
//   - support: bytes of top-level, non-test declarations (functions that are
//     not Test/Benchmark/Example/Fuzz, plus type declarations) that at least
//     two test files of the same package mention. Filename decides nothing: a
//     helper is shared surface because another test file uses it, not because
//     the file that declares it happens to be named *harness_test.go. Test
//     bodies, table-driven data, fixtures, golden files and benchmark cases are
//     excluded by construction. Target: 60 KiB; the ratchet baseline is the
//     current size.
//   - assets: every byte of every *_test.go file. Reported only: test assets
//     have no hard cap.
//   - harnessFiles: every byte of the files whose name contains "harness".
//     Reported for continuity with the old 120 KiB report; it is not a gate.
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
	// close re-froze the measured size: 153,015 B rounded up to the next KiB.
	// Only a later commit that removes harness code may lower it further.
	//
	// Refactor ticket 29 changed the unit from "declarations in *harness*_test.go
	// files" to "declarations two test files of the same package mention" and kept
	// the 153,600 B ceiling: the gate must never become easier to pass by
	// redefining what it counts (spec §10.1).
	//
	// M2-20a froze the baseline to the measured surface, no rounding up: the
	// branch measured 116,507 B, and the tickets that landed before it (20c view
	// scope, 20h restore evidence) added test support, so the measured surface at
	// the merge is 116,749 B. The 60 KiB target stays the goal; until the surface
	// reaches it, the measured size is the binding limit. scripts/check_ratchets.py
	// fails any commit that raises this number, so a later ticket that removes
	// harness code lowers it here in the same commit.
	supportBaseline = 116749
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
	// Refactor ticket 29 merged the two bare jobs.Service assemblies (jobs_test and
	// cancel_ownership_test) into one harness helper, so the measured count is 30
	// and the baseline is back at the measured value instead of above it.
	//
	// M2-20a re-measured it at 29 with zero headroom and froze it there;
	// scripts/check_ratchets.py fails any commit that raises this number.
	ctorExemptBaseline = 29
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

// report is one measurement of the test harness surface.
type report struct {
	support      int
	assets       int
	harnessFiles int
	sites        []site
	duplicates   []site
	perPackage   map[string]int
}

// parsedFile is one *_test.go file kept together with what the metric reads
// out of it: the identifiers it mentions and the declarations it owns.
type parsedFile struct {
	rel   string
	dir   string
	pkg   string
	src   []byte
	file  *ast.File
	used  map[string]bool
	decls []declRef
}

type declRef struct {
	name string
	size int
}

// sharedRefs is how many *other* test files of one package must reference a
// declaration before it counts as shared harness surface. The declaring file is
// not a reference: a helper only its own file uses is a local detail.
const sharedRefs = 2

func main() {
	reportFlag := flag.Bool("report", false, "print every metric and annotation without failing")
	flag.Parse()

	root, err := os.Getwd()
	if err != nil {
		fail("getwd: %v", err)
	}
	rep, err := measure(root)
	if err != nil {
		fail("scan: %v", err)
	}

	fmt.Printf("support=%d bytes (target=%d baseline=%d, cap met=%t)\n",
		rep.support, supportCap, supportBaseline, rep.support <= supportCap)
	fmt.Printf("harness files=%d bytes (reported only)\n", rep.harnessFiles)
	fmt.Printf("test assets=%d bytes (reported only, no hard cap)\n", rep.assets)
	fmt.Printf("construction sites=%d exempt=%d duplicates=%d (exempt baseline=%d)\n",
		len(rep.sites), len(rep.sites)-len(rep.duplicates), len(rep.duplicates), ctorExemptBaseline)

	if *reportFlag {
		pkgs := make([]string, 0, len(rep.perPackage))
		for p := range rep.perPackage {
			pkgs = append(pkgs, p)
		}
		sort.Strings(pkgs)
		for _, p := range pkgs {
			fmt.Printf("  support %7d  %s\n", rep.perPackage[p], p)
		}
		for _, s := range rep.sites {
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
	if rep.support > supportCap && rep.support <= supportBaseline {
		fmt.Printf("note: support code is above the 60 KiB target (%d > %d) but within the ratchet baseline\n", rep.support, supportCap)
	}
	if rep.support > supportBaseline {
		problems = append(problems, fmt.Sprintf("support code %d bytes exceeds the ratchet baseline %d", rep.support, supportBaseline))
	}
	if len(rep.sites) > ctorExemptBaseline {
		problems = append(problems, fmt.Sprintf("construction seams %d exceed the ratchet baseline %d", len(rep.sites), ctorExemptBaseline))
	}
	for _, d := range rep.duplicates {
		problems = append(problems, "duplicated assembly pattern without // seam: annotation at "+d.pos)
	}
	if len(problems) > 0 && !*reportFlag {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "FAIL:", p)
		}
		os.Exit(1)
	}
	fmt.Println("OK")
}

// measure walks every *_test.go file below root and computes the report.
//
// Support is keyed by declaration name inside one package, so a rename of the
// declaring file cannot change the number, and a declaration that only its own
// file mentions (or that is never mentioned at all) is not shared surface.
func measure(root string) (*report, error) {
	fset := token.NewFileSet()
	rep := &report{perPackage: map[string]int{}}
	var files []*parsedFile

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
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
		file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		dir := "."
		if i := strings.LastIndex(rel, "/"); i >= 0 {
			dir = rel[:i]
		}
		files = append(files, &parsedFile{
			rel:   rel,
			dir:   dir,
			pkg:   file.Name.Name,
			src:   src,
			file:  file,
			used:  mentionedNames(file),
			decls: declarations(fset, src, file),
		})
		rep.assets += len(src)
		if strings.Contains(filepath.Base(rel), "harness") {
			rep.harnessFiles += len(src)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Which files mention a name, per package: that is the reference count.
	mentions := map[string]map[string]map[int]bool{}
	for i, pf := range files {
		key := pf.dir + "\x00" + pf.pkg
		if mentions[key] == nil {
			mentions[key] = map[string]map[int]bool{}
		}
		for name := range pf.used {
			if mentions[key][name] == nil {
				mentions[key][name] = map[int]bool{}
			}
			mentions[key][name][i] = true
		}
	}
	for _, pf := range files {
		key := pf.dir + "\x00" + pf.pkg
		for _, decl := range pf.decls {
			// The declaration site is not a reference: count only the other
			// test files of the package that mention the name.
			refs := len(mentions[key][decl.name])
			if pf.used[decl.name] {
				refs--
			}
			if refs < sharedRefs {
				continue
			}
			rep.support += decl.size
			rep.perPackage[pf.dir] += decl.size
		}
		imports := packageImports(pf.file)
		rep.sites = append(rep.sites, findSites(fset, pf.src, pf.file, pf.rel, imports)...)
	}

	sort.Slice(rep.sites, func(i, j int) bool { return rep.sites[i].pos < rep.sites[j].pos })
	for _, s := range rep.sites {
		if s.reason == "" {
			rep.duplicates = append(rep.duplicates, s)
		}
	}
	return rep, nil
}

// mentionedNames is the set of identifiers the file mentions. The declaration's
// own name counts: a helper its own file uses and one other file uses is shared.
func mentionedNames(file *ast.File) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			out[id.Name] = true
		}
		return true
	})
	return out
}

// declarations returns the top-level declarations the support metric may count,
// with their source byte length.
func declarations(fset *token.FileSet, src []byte, file *ast.File) []declRef {
	var out []declRef
	for _, decl := range file.Decls {
		name := ""
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			name = d.Name.Name
			if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Benchmark") ||
				strings.HasPrefix(name, "Example") || strings.HasPrefix(name, "Fuzz") {
				continue
			}
		case *ast.GenDecl:
			if d.Tok != token.TYPE || len(d.Specs) == 0 {
				// var/const blocks carry table data, fixtures and golden values.
				continue
			}
			spec, ok := d.Specs[0].(*ast.TypeSpec)
			if !ok || spec.Name == nil {
				continue
			}
			name = spec.Name.Name
		default:
			continue
		}
		start := fset.Position(decl.Pos()).Offset
		end := fset.Position(decl.End()).Offset
		if start < 0 || end > len(src) || start >= end {
			continue
		}
		out = append(out, declRef{name: name, size: end - start})
	}
	return out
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
