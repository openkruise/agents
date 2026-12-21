/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
)

func main() {
	base := flag.String("base", "", "target commit used as the baseline")
	head := flag.String("head", "", "commit to check (defaults to the working tree)")
	flag.Parse()
	ok, err := check(*base, *head, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Check sandbox layering:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
	fmt.Println("Sandbox layering check passed")
}

func git(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...) // #nosec G204 -- fixed executable, arguments passed without a shell
	out, err := cmd.Output()
	if failure, ok := err.(*exec.ExitError); ok {
		if args[0] == "grep" && failure.ExitCode() == 1 && len(failure.Stderr) == 0 {
			return nil, nil // No matching paths.
		}
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), bytes.TrimSpace(failure.Stderr))
	}
	return out, err
}

func fileAt(ref, file string) ([]byte, error) {
	if ref == "" {
		return os.ReadFile(file) // #nosec G304 -- repository-relative path reported by git
	}
	return git("show", ref+":"+file)
}

func commit(ref string) (string, error) {
	out, err := git("rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(string(out)), err
}

// check compares snapshot findings per file, symbol and use. Counts let an
// existing use pass without granting an exemption to other uses of its symbol.
func check(base, head string, diagnostics io.Writer) (bool, error) {
	if base == "" {
		return false, fmt.Errorf("-base is required")
	}
	base, err := commit(base)
	if err != nil {
		return false, err
	}
	args := []string{"diff", "--name-status", "-z", "--find-renames", "--diff-filter=ADMRT", base}
	if head != "" {
		head, err = commit(head)
		if err != nil {
			return false, err
		}
		args = append(args, head)
	}
	// Exclude fixtures before rename detection, otherwise an identical
	// test copy can steal the baseline of a moved production file.
	dirs := []string{"pkg/servers", "pkg/sandbox-manager", ":(exclude,glob)**/*_test.go", ":(exclude,glob)**/testdata/**"}
	changed, err := git(append(append(args, "--"), dirs...)...)
	if err != nil {
		return false, err
	}
	var files []fileChange
	var deleted []string
	fields := gitFields(changed)
	for i := 0; i < len(fields); i += 2 {
		status, file := fields[i], fields[i+1]
		switch status[0] {
		case 'D':
			if productionGoFile(file) {
				deleted = append(deleted, file)
			}
		case 'R':
			i++
			files = append(files, fileChange{previous: file, current: fields[i+1]})
		case 'A':
			files = append(files, fileChange{current: file})
		default:
			files = append(files, fileChange{previous: file, current: file})
		}
	}
	if head == "" {
		untracked, err := git(append([]string{"ls-files", "--others", "--exclude-standard", "-z", "--"}, dirs...)...)
		if err != nil {
			return false, err
		}
		renames, err := workingTreeMoves(base, deleted, gitFields(untracked))
		if err != nil {
			return false, err
		}
		files = append(files, renames...)
	}

	return compareFiles(base, head, files, diagnostics)
}

func compareFiles(base, head string, files []fileChange, diagnostics io.Writer) (bool, error) {
	var before, after map[string]bool
	for _, change := range files {
		if path.Dir(change.current) == manager && productionGoFile(change.current) {
			var err error
			if before, err = runtimeInjectors(base); err != nil {
				return false, err
			}
			if after, err = runtimeInjectors(head); err != nil {
				return false, err
			}
			break
		}
	}
	passed := true
	for _, change := range files {
		file := change.current
		if !productionGoFile(file) {
			continue
		}
		var old []violation
		if productionGoFile(change.previous) {
			src, err := fileAt(base, change.previous)
			if err != nil {
				return false, err
			}
			old, err = inspect(change.previous, src, before)
			if err != nil {
				return false, fmt.Errorf("baseline: %w", err)
			}
		}
		src, err := fileAt(head, file)
		if err != nil {
			return false, err
		}
		findings, err := inspect(file, src, after)
		if err != nil {
			return false, fmt.Errorf("candidate: %w", err)
		}
		for _, finding := range newViolations(old, findings) {
			fmt.Fprintf(diagnostics, "%s: %s (%s)\n", finding.pos, finding.key.rule, finding.key.symbol)
			passed = false
		}
	}
	return passed, nil
}

type fileChange struct {
	previous, current string
}

func gitFields(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
}

func productionGoFile(file string) bool {
	name := path.Base(file)
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") &&
		!strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".") &&
		!strings.Contains(file, "/testdata/")
}

// Git recognizes staged and committed renames. Pair an unstaged move only
// when the new untracked file exactly matches a deleted baseline file.
func workingTreeMoves(base string, deleted, untracked []string) ([]fileChange, error) {
	byContents := make(map[string][]string)
	for _, file := range deleted {
		src, err := fileAt(base, file)
		if err != nil {
			return nil, err
		}
		byContents[string(src)] = append(byContents[string(src)], file)
	}
	var changes []fileChange
	for _, file := range untracked {
		if !productionGoFile(file) {
			continue
		}
		change := fileChange{current: file}
		if len(byContents) > 0 {
			src, err := os.ReadFile(file) // #nosec G304 -- git reports repository-relative paths
			if err != nil {
				return nil, err
			}
			if matches := byContents[string(src)]; len(matches) > 0 {
				change.previous = matches[0]
				byContents[string(src)] = matches[1:]
			}
		}
		changes = append(changes, change)
	}
	return changes, nil
}

const (
	module        = "github.com/openkruise/agents/"
	manager       = "pkg/sandbox-manager"
	infra         = manager + "/infra"
	servers       = "pkg/servers"
	e2bDir        = servers + "/e2b"
	nativeAPI     = "api/v1alpha1"
	cachePkg      = "pkg/cache"
	clientsPkg    = manager + "/clients"
	managerType   = manager + ".SandboxManager"
	builderType   = manager + ".SandboxManagerBuilder"
	claimOptions  = ".ClaimSandboxOptions"
	cloneOptions  = ".CloneSandboxOptions"
	infraType     = infra + ".Infrastructure"
	getInfra      = "GetInfra"
	buildType     = infra + ".TemplateBuild"
	entryType     = manager + ".TemplateEntry"
	artifactValue = "infra.TemplateBuild.CheckpointID"
)

func within(name, dir string) bool {
	return name == dir || strings.HasPrefix(name, dir+"/")
}

type violationKey struct {
	rule, symbol, use string
}

type violation struct {
	key               violationKey
	pos               token.Position
	scope, body, line string
}

// Pair unchanged uses first so that inserting a violation before a legacy
// one reports the inserted line. Then allow edits within the same function
// and pure function renames. Each legacy use can be matched only once.
func newViolations(old, current []violation) []violation {
	// Reserve existing functions' matches before pairing renamed bodies.
	for _, match := range []func(violation, violation) bool{
		func(a, b violation) bool { return a.scope == b.scope && a.line == b.line },
		func(a, b violation) bool { return a.scope == b.scope },
		func(a, b violation) bool { return a.body != "" && a.body == b.body },
	} {
		unmatched := current[:0]
	candidate:
		for _, v := range current {
			for i, prev := range old {
				if match(v, prev) && v.key.coveredBy(prev.key) {
					old = append(old[:i], old[i+1:]...)
					continue candidate
				}
			}
			unmatched = append(unmatched, v)
		}
		current = unmatched
	}
	return current
}

// A newly added conjunct narrows a call. Removing an existing guard
// or changing the actual operation must not consume the same baseline.
func (k violationKey) coveredBy(old violationKey) bool {
	if k.rule != old.rule || k.symbol != old.symbol {
		return false
	}
	current, previous := strings.Split(k.use, "\n"), strings.Split(old.use, "\n")
	if current[len(current)-1] != previous[len(previous)-1] {
		return false
	}
	for _, guard := range previous[:len(previous)-1] {
		if !slices.Contains(current[:len(current)-1], guard) {
			return false
		}
	}
	return true
}

func inspect(filename string, src []byte, injectors map[string]bool) ([]violation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	dir := path.Dir(filename)
	imports := make(map[string]string)
	methods := make(map[string]*ast.FuncType)
	types := localTypes{dir: dir, imports: imports, scope: file.Scope, methods: methods}
	var findings []violation
	var scope, body string
	lines := strings.Split(string(src), "\n")
	add := func(pos token.Pos, rule, symbol, use string) {
		location := fset.PositionFor(pos, false)
		findings = append(findings, violation{
			key: violationKey{rule, symbol, use}, pos: location,
			scope: scope, body: body, line: strings.TrimSpace(lines[location.Line-1]),
		})
	}
	for _, imp := range file.Imports {
		pkg, _ := strconv.Unquote(imp.Path.Value)
		pkg = strings.TrimPrefix(pkg, module)
		alias := path.Base(pkg)
		if pkg == manager {
			alias = "sandbox_manager"
		}
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		imports[alias] = pkg
		// Some packages are prohibited only for specific symbols. Dot imports
		// would hide these uses from selector matching, so reject that form.
		if rule := importRule(dir, filename, pkg); rule != "" {
			add(imp.Pos(), rule, pkg, "")
		} else if alias == "." && (pkg == nativeAPI || pkg == infra || pkg == cachePkg || pkg == kubeRuntime || within(pkg, "pkg/utils/runtime") || assembly(filename, pkg)) {
			add(imp.Pos(), "qualified-layer-import: use a package qualifier so layer-specific symbols can be checked", pkg, "")
		}
	}
	for _, decl := range file.Decls {
		if method := types.methodName(decl); method != "" {
			methods[method] = decl.(*ast.FuncDecl).Type
		}
	}
	for _, decl := range file.Decls {
		types.assignments = make(map[*ast.Object][]*ast.AssignStmt)
		scope, body = types.methodName(decl), ""
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			body = string(src[fn.Body.Pos()-1 : fn.Body.End()-1])
		}
		ast.Inspect(decl, func(node ast.Node) bool {
			if assign, ok := node.(*ast.AssignStmt); ok && assign.Tok == token.ASSIGN {
				types.recordAssignments(assign)
			}
			if id, ok := node.(*ast.Ident); ok {
				switch {
				case dir == manager && injectors[id.Name] && functionReference(id):
					use := strings.Replace(enclosingUse(decl, id), ":call "+id.Name, ":call injector", 1)
					add(id.Pos(), runtimeInjection, "runtime injector", use)
				case types.isArtifactRead(id):
					add(id.Pos(), buildArtifact, artifactValue, enclosingUse(decl, id))
				}
			}
			sel, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if rule, symbol := types.selectorRule(filename, scope, sel); rule != "" {
				add(sel.Sel.Pos(), rule, symbol, enclosingUse(decl, sel))
			}
			return true
		})
	}
	return findings, nil
}

// Index direct injector functions in each snapshot. The package may move
// or rename a helper, or keep the name after moving injection to Infra.
func runtimeInjectors(ref string) (map[string]bool, error) {
	args := []string{"grep", "-l", "-z", "-F", "-e", runtimeConstant}
	if ref == "" {
		args = append(args, "--untracked")
	} else {
		args = append(args, ref)
	}
	paths, err := git(append(args, "--", ":(glob)"+manager+"/*.go", ":(exclude,glob)**/*_test.go")...)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, entry := range gitFields(paths) {
		file := strings.TrimPrefix(entry, ref+":")
		if !productionGoFile(file) {
			continue
		}
		src, err := fileAt(ref, file)
		if err != nil {
			return nil, err
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		if err != nil {
			return nil, err
		}
		indexInjectors(parsed, names)
	}
	return names, nil
}

func indexInjectors(file *ast.File, names map[string]bool) {
	imports := map[string]string{}
	for _, imp := range file.Imports {
		pkg, _ := strconv.Unquote(imp.Path.Value)
		if pkg == module+nativeAPI {
			alias := path.Base(nativeAPI)
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			imports[alias] = nativeAPI
		}
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			if sel, ok := node.(*ast.SelectorExpr); ok && sel.Sel.Name == runtimeConstant && qualifier(sel.X, imports) == nativeAPI {
				names[fn.Name.Name] = true
			}
			return true
		})
	}
}

func functionReference(id *ast.Ident) bool {
	if id.Obj == nil {
		return true // package declaration in a sibling file
	}
	fn, ok := id.Obj.Decl.(*ast.FuncDecl)
	return ok && fn.Name != id
}

func (t localTypes) selectorRule(file, scope string, sel *ast.SelectorExpr) (string, string) {
	name := sel.Sel.Name
	if pkg := qualifier(sel.X, t.imports); pkg != "" {
		return symbolRule(t.dir, file, scope, pkg, name), pkg + "." + name
	}
	if name == "CheckpointID" && within(t.dir, servers) && t.name(sel, 0, nil) == artifactValue {
		return buildArtifact, artifactValue
	}
	owner := t.name(sel.X, 0, nil)
	return instanceRule(t.dir, owner, name), owner + "." + name
}

func qualifier(expr ast.Expr, imports map[string]string) string {
	id, ok := expr.(*ast.Ident)
	if ok && id.Obj == nil {
		return imports[id.Name]
	}
	return ""
}

// Observe direct local assignments in source order. This deliberately
// does not try to merge control-flow paths or follow mutable object fields.
func (t localTypes) recordAssignments(stmt *ast.AssignStmt) {
	for _, lhs := range stmt.Lhs {
		if id, ok := lhs.(*ast.Ident); ok && id.Obj != nil {
			t.assignments[id.Obj] = append(t.assignments[id.Obj], stmt)
		}
	}
}

func (t localTypes) isArtifactRead(id *ast.Ident) bool {
	if !within(t.dir, servers) || id.Obj == nil || id.Obj.Kind != ast.Var || id.Pos() == id.Obj.Pos() {
		return false
	}
	if writes := t.assignments[id.Obj]; len(writes) != 0 && id.Pos() < writes[len(writes)-1].TokPos {
		return false
	}
	return t.name(id, 0, nil) == artifactValue
}

func (t localTypes) methodName(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return ""
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return t.name(fn.Recv.List[0].Type, 0, nil) + "." + fn.Name.Name
}

// Count uses by role. Renaming a local variable does not widen the debt,
// but turning an existing read into a delivery condition does.
func enclosingUse(decl ast.Decl, sel ast.Node) string {
	role := "read"
	var guards []string
	ast.Inspect(decl, func(node ast.Node) bool {
		if node == nil || node.Pos() > sel.Pos() || node.End() < sel.End() {
			return false
		}
		var condition ast.Expr
		switch node := node.(type) {
		case *ast.IfStmt:
			condition = node.Cond
			// Removing a guard can extend a legacy use to requests that
			// previously skipped it without adding another selector.
			if sel.Pos() >= node.Body.Pos() {
				branch := "if "
				if node.Else != nil && sel.Pos() >= node.Else.Pos() {
					branch = "else "
				}
				guards = appendGuards(guards, branch, condition)
			}
		case *ast.SwitchStmt:
			if node.Tag != nil && node.Tag.Pos() <= sel.Pos() && sel.End() <= node.Tag.End() {
				role = switchKey(node)
				return false
			}
		case *ast.ForStmt:
			condition = node.Cond
		case *ast.CaseClause:
			for _, expr := range node.List {
				if expr.Pos() <= sel.Pos() && sel.End() <= expr.End() {
					condition = expr
					break
				}
			}
		case *ast.AssignStmt:
			// Moving a legacy field write to a local variable or another
			// field changes the use even if the number of reads is unchanged.
			role = "assign"
			for _, lhs := range node.Lhs {
				if dst, ok := lhs.(*ast.SelectorExpr); ok {
					role += "." + dst.Sel.Name
				}
			}
		case *ast.CallExpr:
			role += ":call " + expressionKey(node.Fun)
		case *ast.BinaryExpr, *ast.UnaryExpr, *ast.SliceExpr, *ast.IndexExpr:
			// A conversion or rewrite is different from passing the value
			// through unchanged, even when the destination is unchanged.
			role += ":" + expressionKey(node.(ast.Expr))
		case *ast.ReturnStmt, *ast.KeyValueExpr, *ast.ValueSpec:
			role = fmt.Sprintf("%T", node)
		}
		if condition != nil && condition.Pos() <= sel.Pos() && sel.End() <= condition.End() {
			role = "condition " + expressionKey(condition)
			return false
		}
		return true
	})
	return strings.Join(append(guards, role), "\n")
}

func appendGuards(guards []string, branch string, expr ast.Expr) []string {
	expr = ast.Unparen(expr)
	if binary, ok := expr.(*ast.BinaryExpr); ok && branch == "if " && binary.Op == token.LAND {
		guards = appendGuards(guards, branch, binary.X)
		return appendGuards(guards, branch, binary.Y)
	}
	return append(guards, branch+expressionKey(expr))
}

// A new case can interpret a backend value without reading the tag again.
func switchKey(stmt *ast.SwitchStmt) string {
	parts := []string{"switch", expressionKey(stmt.Tag)}
	for _, clause := range stmt.Body.List {
		parts = append(parts, "case")
		for _, expr := range clause.(*ast.CaseClause).List {
			parts = append(parts, expressionKey(expr))
		}
	}
	return strings.Join(parts, " ")
}

// Ignore local variable spelling while retaining fields, operators, calls
// and literals, e.g. a new test for a backend-specific ID prefix.
func expressionKey(expr ast.Expr) string {
	names := make(map[*ast.Ident]string)
	ast.Inspect(expr, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok && id.Obj != nil && id.Obj.Kind == ast.Var {
			names[id] = id.Name
			id.Name = "_"
		}
		return true
	})
	key := types.ExprString(expr)
	for id, name := range names {
		id.Name = name
	}
	return key
}

// localTypes follows declared types and call signatures without loading Go
// packages. It covers local aliases and bindings, including multiple returns.
type localTypes struct {
	dir         string
	imports     map[string]string
	scope       *ast.Scope
	methods     map[string]*ast.FuncType
	assignments map[*ast.Object][]*ast.AssignStmt
}

func (t localTypes) name(expr ast.Expr, result int, seen map[ast.Expr]bool) string {
	if expr == nil || seen[expr] {
		return ""
	}
	if seen == nil {
		seen = map[ast.Expr]bool{}
	}
	seen[expr] = true
	switch expr := expr.(type) {
	case *ast.Ident:
		return t.identifier(expr, seen)
	case *ast.BinaryExpr:
		if t.name(expr.X, 0, seen) == artifactValue || t.name(expr.Y, 0, seen) == artifactValue {
			return artifactValue
		}
	case *ast.ArrayType:
		return "[]" + t.name(expr.Elt, 0, seen)
	case *ast.IndexExpr:
		return element(t.name(expr.X, 0, seen))
	case *ast.StarExpr:
		return t.name(expr.X, 0, seen)
	case *ast.UnaryExpr:
		if expr.Op == token.RANGE && result == 1 {
			return element(t.name(expr.X, 0, seen))
		}
		if expr.Op == token.AND || expr.Op == token.NOT {
			return t.name(expr.X, 0, seen)
		}
	case *ast.ParenExpr:
		return t.name(expr.X, result, seen)
	case *ast.CompositeLit:
		return t.name(expr.Type, 0, seen)
	case *ast.TypeAssertExpr:
		if result == 0 {
			return t.name(expr.Type, 0, seen)
		}
	case *ast.SelectorExpr:
		if pkg := qualifier(expr.X, t.imports); pkg != "" {
			return pkg + "." + expr.Sel.Name
		}
		return t.field(t.name(expr.X, 0, seen), expr.Sel.Name, seen)
	case *ast.CallExpr:
		return t.callResult(expr, result, seen)
	}
	return ""
}

func (t localTypes) identifier(expr *ast.Ident, seen map[ast.Expr]bool) string {
	if expr.Obj == nil {
		// A type can be declared in another file of the same package.
		return expr.Name
	}
	// Reassigning a typed receiver (including to nil) does not change
	// its type. Follow later assignments only for local value copies.
	declared := t.declaredType(expr.Obj, seen)
	switch declared {
	case "", "string", "bool", artifactValue:
		// A copy retains the value from the point at which it was made.
		writes := t.assignments[expr.Obj]
		for i := len(writes) - 1; i >= 0; i-- {
			if expr.Pos() >= writes[i].End() {
				return t.assignmentValue(expr.Obj, writes[i], seen)
			}
		}
	}
	return declared
}

func (t localTypes) declaredType(obj *ast.Object, seen map[ast.Expr]bool) string {
	switch decl := obj.Decl.(type) {
	case *ast.Field:
		return t.name(decl.Type, 0, seen)
	case *ast.ValueSpec:
		for i, name := range decl.Names {
			if name.Obj == obj {
				value := t.binding(decl.Values, i, seen)
				if decl.Type == nil || value == artifactValue {
					return value
				}
			}
		}
		return t.name(decl.Type, 0, seen)
	case *ast.TypeSpec:
		if decl.Assign.IsValid() {
			return t.name(decl.Type, 0, seen)
		}
		return decl.Name.Name
	case *ast.AssignStmt:
		return t.assignmentValue(obj, decl, seen)
	}
	return ""
}

func (t localTypes) assignmentValue(obj *ast.Object, assign *ast.AssignStmt, seen map[ast.Expr]bool) string {
	for i, lhs := range assign.Lhs {
		if id, ok := lhs.(*ast.Ident); ok && id.Obj == obj {
			return t.binding(assign.Rhs, i, seen)
		}
	}
	return ""
}

func element(collection string) string {
	elem, ok := strings.CutPrefix(collection, "[]")
	if !ok {
		return ""
	}
	return elem
}

func (t localTypes) binding(values []ast.Expr, index int, seen map[ast.Expr]bool) string {
	if len(values) == 1 {
		return t.name(values[0], index, seen)
	}
	if index < len(values) {
		return t.name(values[index], 0, seen)
	}
	return ""
}

func (t localTypes) field(owner, field string, seen map[ast.Expr]bool) string {
	if obj := t.scope.Lookup(owner); obj != nil && obj.Kind == ast.Typ {
		spec := obj.Decl.(*ast.TypeSpec)
		if typ, ok := spec.Type.(*ast.StructType); ok {
			for _, member := range typ.Fields.List {
				for _, id := range member.Names {
					if id.Name == field {
						return t.name(member.Type, 0, seen)
					}
				}
			}
		}
	}
	// Known fields declared outside the file being inspected.
	switch {
	case (owner == buildType || owner == infra+".TemplateBuildCandidate") && field == "CheckpointID":
		return artifactValue
	case owner == entryType && (field == "Build" || field == "LatestBuild"):
		return buildType
	case field == "Infra" && (owner == manager+claimOptions || owner == manager+cloneOptions):
		return infra + strings.TrimPrefix(owner, manager)
	case (owner == infra+claimOptions || owner == infra+cloneOptions) && field == "TemplateBuild":
		return buildType
	case t.dir == e2bDir && owner == "Controller" && field == "manager":
		return managerType
	case t.dir == manager && owner == "SandboxManager" && field == "infra":
		return infraType
	}
	return ""
}

func (t localTypes) callResult(call *ast.CallExpr, result int, seen map[ast.Expr]bool) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		if fn.Obj != nil {
			if decl, ok := fn.Obj.Decl.(*ast.FuncDecl); ok {
				return t.resultType(decl.Type, result, seen)
			}
		} else if fn.Name == "new" && len(call.Args) == 1 && result == 0 {
			return t.name(call.Args[0], 0, seen)
		}
	case *ast.SelectorExpr:
		if result == 0 && qualifier(fn.X, t.imports) == cachePkg &&
			(fn.Sel.Name == "NewCache" || fn.Sel.Name == "NewCacheWithHealth") {
			return cachePkg + ".Cache"
		}
		owner := t.name(fn.X, 0, seen)
		if typ := t.methods[owner+"."+fn.Sel.Name]; typ != nil {
			return t.resultType(typ, result, seen)
		}
		// The E2B helper can be called from another file in the package.
		if t.dir == e2bDir && owner == "Controller" && fn.Sel.Name == "resolveCreateSource" && result == 1 {
			return buildType
		}
		if result == 0 {
			// Manager methods use unqualified receiver types inside the package.
			if t.dir == manager && (owner == "SandboxManager" || owner == "SandboxManagerBuilder") {
				owner = manager + "." + owner
			}
			return managerResult(qualifier(fn.X, t.imports), owner, fn.Sel.Name)
		}
	}
	return ""
}

func managerResult(pkg, owner, method string) string {
	switch {
	case pkg == manager && method == "NewSandboxManagerBuilder":
		return builderType
	case owner == builderType && strings.HasPrefix(method, "With"):
		return builderType
	case owner == builderType && method == "Build":
		return managerType
	case owner == managerType:
		switch method {
		case "ResolveTemplateBuild", "GetTemplateBuild":
			return buildType
		case "GetCatalogEntry":
			return entryType
		case "ListTemplateCatalog":
			return "[]" + entryType
		case getInfra:
			return infraType
		}
	}
	return ""
}

func (t localTypes) resultType(fn *ast.FuncType, index int, seen map[ast.Expr]bool) string {
	if fn.Results != nil {
		for _, field := range fn.Results.List {
			count := max(1, len(field.Names))
			if index < count {
				return t.name(field.Type, 0, seen)
			}
			index -= count
		}
	}
	return ""
}

const (
	apiBypass        = "api-infra-bypass: call Manager with neutral inputs; concrete backend operations belong in Infra"
	reverseAPI       = "api-dependency: protocol models and behavior belong in the API layer"
	backendRead      = "manager-backend-state: read and write native Sandbox resources in concrete Infra"
	nativeContract   = "infra-native-contract: expose neutral values; keep native backend objects and clients in concrete Infra"
	runtimeConstant  = "RuntimeConfigForInjectAgentRuntime"
	runtimeInjection = "manager-runtime-injection: configure and inject the runtime in concrete Infra"
	buildArtifact    = "api-build-artifact: resolve the Build artifact in concrete Infra and choose the delivery path in Manager"
	kubeRuntime      = "k8s.io/apimachinery/pkg/runtime"
)

func instanceRule(dir, owner, name string) string {
	switch {
	case within(dir, servers) && name == getInfra && owner == managerType:
		return apiBypass
	case dir == clientsPkg && owner == "SandboxClient":
		return backendRead
	case owner == cachePkg+".Cache" || owner == cachePkg+".Provider":
		// Startup may configure and run the cache. Backend reads belong
		// in concrete Infra even in a function that also wires dependencies.
		switch name {
		case "EnableTemplateBuilds", "WithVolumeInformers", "SandboxInformerHealthy", "Run", "Stop":
			return ""
		}
		fallthrough
	case name == "GetCache" && owner == infraType:
		if within(dir, servers) {
			return apiBypass
		}
		if within(dir, manager) && !within(dir, infra) {
			return backendRead
		}
	}
	return ""
}

func importRule(dir, file, pkg string) string {
	// The repository's generated clients, informers and listers all
	// provide native Sandbox access, including through existing imports.
	nativeClient := within(pkg, "client")
	switch {
	case pkg == "pkg/features":
		return "controller-feature: feature gates belong to the independent Controller"
	case within(dir, servers) && (nativeClient || concreteInfra(pkg) || within(pkg, "pkg/sandboxtemplate")):
		return apiBypass
	case within(dir, manager) && within(pkg, servers):
		return reverseAPI
	case dir == infra && (nativeClient || concreteInfra(pkg) || pkg == clientsPkg || pkg == nativeAPI || nativePackage(pkg)):
		return nativeContract
	case within(dir, manager) && !within(dir, infra) &&
		(nativeClient || concreteInfra(pkg) && !assembly(file, pkg) || within(pkg, "pkg/sandboxtemplate")):
		return backendRead
	}
	return ""
}

func symbolRule(dir, file, scope, pkg, name string) string {
	if rule := importRule(dir, file, pkg); rule != "" {
		return rule
	}
	if pkg == clientsPkg && name == "SandboxClient" {
		switch {
		case within(dir, servers):
			return apiBypass
		case !within(dir, infra):
			return backendRead
		}
	}
	switch {
	case within(dir, servers):
		if (pkg == nativeAPI && nativeSandboxSymbol(name)) || (pkg == cachePkg && cacheResourceSymbol(name)) ||
			(pkg == infra && (name == "Infrastructure" || name == "TemplateBuildProvider" || name == "Builder")) {
			return apiBypass
		}
	case dir == infra:
		if pkg == cachePkg || (pkg == kubeRuntime && (name == "Object" || name == "RawExtension" || name == "Unknown" || name == "Scheme")) {
			return nativeContract
		}
	case within(dir, manager) && !within(dir, infra):
		return managerSymbolRule(file, scope, pkg, name)
	}
	return ""
}

func managerSymbolRule(file, scope, pkg, name string) string {
	if pkg == nativeAPI && (strings.HasPrefix(name, "RuntimeConfig") || strings.HasPrefix(name, "AnnotationInitRuntime")) ||
		pkg == "pkg/utils/runtime" && (name == "InitRuntime" || name == "GetInitRuntimeRequest" || name == "TransportOptionsFor") {
		return runtimeInjection
	}
	if pkg == nativeAPI && nativeSandboxSymbol(name) || pkg == cachePkg && cacheResourceSymbol(name) ||
		concreteInfra(pkg) && !builderWiring(file, scope, pkg, name) {
		return backendRead
	}
	return ""
}

// The id package contains only neutral identifiers, not a backend.
func concreteInfra(pkg string) bool {
	return strings.HasPrefix(pkg, infra+"/") && pkg != infra+"/id"
}

func builderWiring(file, scope, pkg, name string) bool {
	if !assembly(file, pkg) {
		return false
	}
	return scope == "SandboxManagerBuilder.WithSandboxInfra" && name == "NewInfraBuilder" ||
		scope == "SandboxManagerBuilder.Build" && name == "Infra"
}

func assembly(file, pkg string) bool {
	return path.Dir(file) == manager && pkg == infra+"/sandboxcr"
}

func nativePackage(pkg string) bool {
	return within(pkg, "k8s.io/api") || within(pkg, "k8s.io/client-go") ||
		within(pkg, "sigs.k8s.io/controller-runtime") || within(pkg, "k8s.io/apimachinery/pkg/apis")
}

func nativeSandboxSymbol(name string) bool {
	switch name {
	case "Sandbox", "SandboxList", "SandboxSpec", "SandboxStatus", "SandboxSet", "SandboxSetList",
		"SandboxSetSpec", "SandboxSetStatus", "SandboxTemplate", "SandboxTemplateList", "SandboxTemplateSpec",
		"SandboxTemplateStatus", "SandboxTemplateArtifact", "Checkpoint", "CheckpointList", "CheckpointSpec",
		"CheckpointStatus", "SandboxClaim", "SandboxClaimList", "SandboxClaimSpec", "SandboxClaimStatus":
		return true
	default:
		return false
	}
}

func cacheResourceSymbol(name string) bool {
	switch name {
	case "Provider", "Cache", "GetClaimedSandboxOptions", "GetCheckpointOptions", "PickSandboxSetOptions",
		"ListSandboxSetsOptions", "ListSandboxesOptions", "ListCheckpointsOptions", "ListSandboxesInPoolOptions":
		return true
	default:
		return false
	}
}
