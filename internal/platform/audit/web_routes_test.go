package audit

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// webGap is a path the web calls that no Go route serves yet, with the card
// that owns it. file is relative to web/src.
type webGap struct{ file, path, card string }

// webGaps are the known gaps on main. An entry Go now serves, or that no web
// file calls any more, fails the check.
var webGaps = []webGap{}

// TestWebCallsOnlyServedRoutes reads every /api path web/src calls and fails
// when no Go route serves it.
func TestWebCallsOnlyServedRoutes(t *testing.T) {
	const web = "../../../web/src"
	if _, err := os.Stat(web); err != nil {
		t.Fatalf("the web check reads %s: %v", web, err)
	}
	served := scanAllRegistrations(t, "../..", "../../../cmd", "../../../pkg")
	calls, problems := webRouteProblems(t, web, served, webGaps)
	if calls == 0 {
		t.Fatal("the scan found no /api call under web/src")
	}
	for _, problem := range problems {
		t.Error(problem)
	}
}

// TestWebRoutesFailsOnPlantedPath proves the check bites on a path no Go
// route serves, and that the Go scan now keeps reads and method-less routes.
func TestWebRoutesFailsOnPlantedPath(t *testing.T) {
	web := plantFiles(t, map[string]string{
		"app.ts": "export async function test() {\n  return fetch(\"/api/connectors/test\");\n}\n",
	})
	goDir := plantFiles(t, map[string]string{
		"api.go": "package api\n\nimport \"net/http\"\n\nfunc mount(mux *http.ServeMux) {\n" +
			"\tmux.HandleFunc(\"GET /api/connectors\", nil)\n" +
			"\tmux.Handle(\"/api/v1/provision/\", nil)\n" +
			"}\n",
	})
	served := scanAllRegistrations(t, goDir)
	if !served["GET /api/connectors"] || !served["/api/v1/provision/"] {
		t.Fatalf("served = %v, want the read route and the method-less route", served)
	}
	_, problems := webRouteProblems(t, web, served, nil)
	wantProblems(t, problems, filepath.Join(web, "app.ts")+":2 calls /api/connectors/test, which no Go route serves")
}

// TestWebRoutesMatchesWildcardsAndQueries pins the path matching: ids and
// query strings, a ${...} segment against a Go literal, and a subtree route.
func TestWebRoutesMatchesWildcardsAndQueries(t *testing.T) {
	web := plantFiles(t, map[string]string{
		"calls.ts": "fund(`/api/tasks/${id}/fund`);\n" +
			"fund(\"/api/tasks/fund\");\n" +
			"list(`/api/notifications?limit=${limit}`);\n" +
			"decide(`/api/approvals/${id}/${decision}`);\n" +
			"provision('/api/v1/provision/x');\n",
	})
	served := map[string]bool{
		"POST /api/tasks/{id}/fund":        true,
		"GET /api/notifications":           true,
		"POST /api/approvals/{id}/approve": true,
		"/api/v1/provision/":               true,
	}
	_, problems := webRouteProblems(t, web, served, nil)
	wantProblems(t, problems, filepath.Join(web, "calls.ts")+":2 calls /api/tasks/fund, which no Go route serves")
}

// TestWebRoutesFailsClosedAndSkipsComments proves a path the scan cannot
// read fails with its place, and a route named in a comment is not a call.
func TestWebRoutesFailsClosedAndSkipsComments(t *testing.T) {
	web := plantFiles(t, map[string]string{
		"build.ts": "const a = \"/api/x/\" + id;\n" +
			"// fetch(\"/api/commented\");\n" +
			"/* fetch(\"/api/block\");\n" +
			"   fetch(`/api/block/${id}`); */\n" +
			"const b = \"/api/\";\n" +
			"const c = `/api/x/${id}` + rest;\n",
	})
	_, problems := webRouteProblems(t, web, map[string]bool{"GET /api/x/{id}": true}, nil)
	file := filepath.Join(web, "build.ts")
	wantProblems(t, problems,
		file+`:1 builds an /api path the scan cannot read: "/api/x/"`,
		file+`:5 builds an /api path the scan cannot read: "/api/"`,
		file+":6 builds an /api path the scan cannot read: `/api/x/${id}`",
	)
}

// TestWebRoutesAllowListIsLive proves an allow-list entry goes stale when Go
// serves its path or the web stops calling it, and a live entry passes.
func TestWebRoutesAllowListIsLive(t *testing.T) {
	web := plantFiles(t, map[string]string{
		"gaps.ts": "fetch(\"/api/served\");\nfetch(\"/api/gap\");\n",
	})
	gaps := []webGap{
		{file: "gaps.ts", path: "/api/served", card: "UPM-1"},
		{file: "gaps.ts", path: "/api/gone", card: "UPM-2"},
		{file: "gaps.ts", path: "/api/gap", card: "UPM-3"},
	}
	_, problems := webRouteProblems(t, web, map[string]bool{"GET /api/served": true}, gaps)
	wantProblems(t, problems,
		"allow-list entry gaps.ts /api/served (UPM-1) is stale: a Go route serves it",
		"allow-list entry gaps.ts /api/gone (UPM-2) is stale: no web file calls it",
	)
}

// TestWebRoutesResolvesPathHelpers proves a call built on a one-line path
// helper is checked as one path, an unknown helper call fails closed, and a
// plain ${value}/... template is not a call.
func TestWebRoutesResolvesPathHelpers(t *testing.T) {
	web := plantFiles(t, map[string]string{
		"things.ts": "function thingPath(id: string) { return `/api/things/${encodeURIComponent(id)}`; }\n" +
			"\n" +
			"export const stop = (id: string) => call(`${thingPath(id)}/stop`);\n",
	})
	served := map[string]bool{"GET /api/things/{id}": true}
	_, problems := webRouteProblems(t, web, served, nil)
	wantProblems(t, problems, filepath.Join(web, "things.ts")+":3 calls /api/things/${...}/stop, which no Go route serves")

	served["POST /api/things/{id}/stop"] = true
	_, problems = webRouteProblems(t, web, served, nil)
	wantProblems(t, problems)

	other := plantFiles(t, map[string]string{
		"other.ts": "export const x = (id: string) => call(`${otherPath(id)}/x`);\n" +
			"const key = `${id}/${model}`;\n",
	})
	_, problems = webRouteProblems(t, other, served, nil)
	wantProblems(t, problems, filepath.Join(other, "other.ts")+":1 builds an /api path the scan cannot read: `${otherPath(id)}/x`")
}

// TestWebRoutesLexerEdgeCases proves a regex literal, JSX text with an
// apostrophe, a nested template and a multi-line template do not hide the
// unserved call after them.
func TestWebRoutesLexerEdgeCases(t *testing.T) {
	cases := []struct {
		name, file, src string
		line            int
		path            string
	}{
		{
			name: "regex literal with quotes and slashes", file: "regex.ts",
			src:  "const re = /[\"'`]\\/api\\//g;\nfetch(\"/api/missing/1\");\n",
			line: 2, path: "/api/missing/1",
		},
		{
			name: "JSX text with an apostrophe", file: "count.tsx",
			src: "export const Count = ({ count }: { count: number }) => (\n" +
				"  <p>\n" +
				"    {count} item's\n" +
				"  </p>\n" +
				");\n" +
				"fetch(\"/api/missing/2\");\n",
			line: 6, path: "/api/missing/2",
		},
		{
			name: "nested template", file: "nested.ts",
			src:  "const s = `a ${`b ${c}`} d`;\nfetch(\"/api/missing/3\");\n",
			line: 2, path: "/api/missing/3",
		},
		{
			name: "multi-line template", file: "multi.ts",
			src:  "const s = `line one\nline two ${x}\nline three`;\nfetch(\"/api/missing/4\");\n",
			line: 4, path: "/api/missing/4",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			web := plantFiles(t, map[string]string{tc.file: tc.src})
			_, problems := webRouteProblems(t, web, map[string]bool{}, nil)
			wantProblems(t, problems, fmt.Sprintf("%s:%d calls %s, which no Go route serves", filepath.Join(web, tc.file), tc.line, tc.path))
		})
	}
}

func plantFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func wantProblems(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) && len(got)+len(want) > 0 {
		t.Fatalf("problems = %q, want %q", got, want)
	}
}

// webCall is one /api path a web file calls. file is relative to the root.
type webCall struct {
	file, path string
	line       int
}

// webRouteProblems scans the web files under root and returns how many /api
// calls it found, and every problem: a call no Go pattern serves and no gap
// allows, a literal it cannot read, and a stale gap.
func webRouteProblems(t *testing.T, root string, served map[string]bool, gaps []webGap) (int, []string) {
	t.Helper()
	paths := make([]string, 0, len(served))
	for pattern := range served {
		// "METHOD /path", or a method-less "/path"; matching is by path only.
		if _, path, found := strings.Cut(pattern, " "); found {
			pattern = path
		}
		paths = append(paths, pattern)
	}
	isServed := func(webPath string) bool {
		return slices.ContainsFunc(paths, func(goPath string) bool { return servesPath(goPath, webPath) })
	}

	calls, problems := scanWebCalls(t, root)
	called := map[webGap]bool{}
	for _, call := range calls {
		called[webGap{file: call.file, path: call.path}] = true
		if isServed(call.path) || slices.ContainsFunc(gaps, func(gap webGap) bool { return gap.file == call.file && gap.path == call.path }) {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s:%d calls %s, which no Go route serves", filepath.Join(root, call.file), call.line, call.path))
	}
	for _, gap := range gaps {
		switch {
		case isServed(gap.path):
			problems = append(problems, fmt.Sprintf("allow-list entry %s %s (%s) is stale: a Go route serves it", gap.file, gap.path, gap.card))
		case !called[webGap{file: gap.file, path: gap.path}]:
			problems = append(problems, fmt.Sprintf("allow-list entry %s %s (%s) is stale: no web file calls it", gap.file, gap.path, gap.card))
		}
	}
	return len(calls), problems
}

// servesPath reports whether a Go pattern path serves a web path: the same
// segments, where a Go {name} takes any segment, and a Go path ending in "/"
// or "/{name...}" takes any longer path under it.
func servesPath(goPath, webPath string) bool {
	goSegs, webSegs := strings.Split(goPath, "/"), strings.Split(webPath, "/")
	if last := goSegs[len(goSegs)-1]; last == "" || strings.HasPrefix(last, "{") && strings.HasSuffix(last, "...}") {
		goSegs = goSegs[:len(goSegs)-1]
		if len(webSegs) <= len(goSegs) {
			return false
		}
		webSegs = webSegs[:len(goSegs)]
	}
	if len(webSegs) != len(goSegs) {
		return false
	}
	for i, goSeg := range goSegs {
		webSeg := webSegs[i]
		switch {
		case goSeg == "{$}":
			if webSeg != "" {
				return false
			}
		case goSeg == webSeg, strings.HasPrefix(goSeg, "{") && strings.HasSuffix(goSeg, "}"):
		case strings.Contains(webSeg, "${"):
			// shortcut: a ${...} segment is not checked against its possible values; read the expression if a wrong literal slips through.
		default:
			return false
		}
	}
	return true
}

// scanWebCalls walks the non-test .ts and .tsx files under root and returns
// every /api path they call, and a problem for each literal it cannot read.
// A missing root fails the scan.
func scanWebCalls(t *testing.T, root string) ([]webCall, []string) {
	t.Helper()
	var calls []webCall
	var problems []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() || !strings.HasSuffix(name, ".ts") && !strings.HasSuffix(name, ".tsx") ||
			strings.HasSuffix(name, ".test.ts") || strings.HasSuffix(name, ".test.tsx") || strings.HasPrefix(name, "test-setup.") {
			return nil
		}
		src, err := os.ReadFile(path) //nolint:gosec // the path comes from a walk of this repository
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		file := lexJS(src)
		helpers := file.pathHelpers()
		for _, lit := range file.lits {
			webPath, isCall, ok := file.apiPath(lit, helpers, 0)
			switch {
			case !ok:
				problems = append(problems, fmt.Sprintf("%s:%d builds an /api path the scan cannot read: %s", path, file.line(lit.start), src[lit.start:lit.end]))
			case isCall:
				calls = append(calls, webCall{file: rel, path: webPath, line: file.line(lit.start)})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return calls, problems
}

// apiPath reads one literal as an /api call path, with every ${...}
// expression written as "${...}" and the query or fragment cut. isCall is
// false for a literal that is not an /api path, a plain `${value}/...`
// included; ok is false for one that builds an /api path the scan cannot
// read, such as `${name(...)}/...` where name is no path helper.
func (f *jsFile) apiPath(lit jsLit, helpers map[string]jsLit, depth int) (path string, isCall, ok bool) {
	joined := strings.Join(lit.parts, "${...}")
	switch {
	case strings.HasPrefix(lit.parts[0], "/api/"):
		if joined == "/api/" || f.concatenated(lit) {
			return "", true, false
		}
		return cutQuery(joined), true, true
	case lit.template && lit.parts[0] == "" && len(lit.parts) > 1 && strings.HasPrefix(lit.parts[1], "/"):
		// `${helper(...)}/rest`: the helper's own path, then the rest.
		expr := strings.TrimSpace(lit.exprs[0])
		call := callHead.FindStringSubmatch(expr)
		if call == nil || !strings.HasSuffix(expr, ")") {
			// shortcut: a plain `${value}/...` (a model key, a nav prefix) is not a call, so a variable that holds an /api path is not checked; resolve such variables if one appears.
			return "", false, true
		}
		helper, found := helpers[call[1]]
		if !found || depth > len(helpers) {
			return "", true, false
		}
		base, helperIsCall, helperOK := f.apiPath(helper, helpers, depth+1)
		if !helperIsCall || !helperOK {
			return "", true, false
		}
		return cutQuery(base + strings.TrimPrefix(joined, "${...}")), true, true
	}
	return "", false, true
}

// cutQuery drops a query string or fragment from a path.
func cutQuery(path string) string {
	path, _, _ = strings.Cut(path, "?")
	path, _, _ = strings.Cut(path, "#")
	return path
}

// concatenated reports whether a + follows the literal.
func (f *jsFile) concatenated(lit jsLit) bool {
	rest := bytes.TrimLeft(f.code[lit.end:], " \t\r\n")
	return len(rest) > 0 && rest[0] == '+'
}

// callHead matches the head of a call expression, `name(` or `a.b(`.
var callHead = regexp.MustCompile(`^([\w$.]+)\s*\(`)

// helperHead matches the head of a one-line path helper, up to its return.
var helperHead = regexp.MustCompile(`function\s+(\w+)\s*\([^)]*\)\s*(?::[^{]*)?\{\s*return\s+`)

// helperTail matches what may follow the returned literal: the end of the body.
var helperTail = regexp.MustCompile(`^\s*;?\s*\}`)

// pathHelpers returns the functions whose body is a single return of a
// literal, by name.
func (f *jsFile) pathHelpers() map[string]jsLit {
	byStart := map[int]jsLit{}
	for _, lit := range f.lits {
		byStart[lit.start] = lit
	}
	helpers := map[string]jsLit{}
	for _, m := range helperHead.FindAllSubmatchIndex(f.code, -1) {
		lit, ok := byStart[m[1]]
		if ok && helperTail.Match(f.code[lit.end:]) {
			helpers[string(f.code[m[2]:m[3]])] = lit
		}
	}
	return helpers
}

// jsLit is one string or template literal: its byte range, and for a
// template the text parts around each ${...} expression.
type jsLit struct {
	start, end int
	template   bool
	parts      []string
	exprs      []string
}

// jsFile is one lexed source: the source with comments blanked out, and every
// string and template literal in it, nested ones included.
type jsFile struct {
	src, code  []byte
	lits       []jsLit
	lineStarts []int
}

// line returns the 1-based line of a byte offset.
func (f *jsFile) line(offset int) int {
	n, _ := slices.BinarySearch(f.lineStarts, offset+1)
	return n
}

// lexJS reads TypeScript just far enough to find string and template
// literals and comments. shortcut: a regex literal is told from a division
// by the token before it, and a quote in JSX text opens a string up to the
// end of its line; a full TypeScript parser would be exact, upgrade if a real
// file is misread.
func lexJS(src []byte) *jsFile {
	f := &jsFile{src: src, code: slices.Clone(src), lineStarts: []int{0}}
	for i, c := range src {
		if c == '\n' {
			f.lineStarts = append(f.lineStarts, i+1)
		}
	}
	f.lexCode(0, false)
	return f
}

// lexCode lexes code from i to the end, or inside a template expression to
// the brace that closes it, and returns the offset where it stopped.
func (f *jsFile) lexCode(i int, inExpr bool) int {
	src := f.src
	depth := 0
	for i < len(src) {
		c := src[i]
		next := byte(0)
		if i+1 < len(src) {
			next = src[i+1]
		}
		switch {
		case c == '/' && next == '/':
			for i < len(src) && src[i] != '\n' {
				f.code[i] = ' '
				i++
			}
			continue
		case c == '/' && next == '*':
			end := len(src)
			if k := bytes.Index(src[i+2:], []byte("*/")); k >= 0 {
				end = i + 2 + k + 2
			}
			for ; i < end; i++ {
				if src[i] != '\n' {
					f.code[i] = ' '
				}
			}
			continue
		case c == '"' || c == '\'':
			i = f.lexString(i)
			continue
		case c == '`':
			i = f.lexTemplate(i)
			continue
		case c == '/' && f.regexAt(i):
			i = skipRegex(src, i)
			continue
		case c == '{':
			depth++
		case c == '}':
			if inExpr && depth == 0 {
				return i
			}
			depth--
		}
		i++
	}
	return i
}

// lexString reads a quoted string from its opening quote. A string ends at
// its closing quote, or unterminated at the end of the line.
func (f *jsFile) lexString(i int) int {
	quote := f.src[i]
	j := i + 1
	for j < len(f.src) && f.src[j] != quote && f.src[j] != '\n' {
		if f.src[j] == '\\' {
			j++
		}
		j++
	}
	j = min(j, len(f.src))
	end := min(j+1, len(f.src))
	f.lits = append(f.lits, jsLit{start: i, end: end, parts: []string{string(f.src[i+1 : j])}})
	return end
}

// lexTemplate reads a template literal from its opening backtick, lexing
// each ${...} expression as code.
func (f *jsFile) lexTemplate(i int) int {
	at := len(f.lits)
	f.lits = append(f.lits, jsLit{})
	lit := jsLit{start: i, template: true}
	var part []byte
	j := i + 1
	for j < len(f.src) && f.src[j] != '`' {
		switch {
		case f.src[j] == '\\' && j+1 < len(f.src):
			part = append(part, f.src[j], f.src[j+1])
			j += 2
		case f.src[j] == '$' && j+1 < len(f.src) && f.src[j+1] == '{':
			lit.parts = append(lit.parts, string(part))
			part = nil
			end := f.lexCode(j+2, true)
			lit.exprs = append(lit.exprs, string(f.src[j+2:end]))
			j = end + 1
		default:
			part = append(part, f.src[j])
			j++
		}
	}
	lit.parts = append(lit.parts, string(part))
	lit.end = min(j+1, len(f.src))
	f.lits[at] = lit
	return lit.end
}

// regexWords are the keywords after which a slash starts a regex.
var regexWords = map[string]bool{
	"return": true, "typeof": true, "case": true, "do": true, "else": true, "in": true, "of": true,
	"new": true, "delete": true, "void": true, "throw": true, "instanceof": true, "yield": true, "await": true,
}

// regexAt reports whether the slash at i starts a regex literal, from the
// token before it. A slash right after "<" closes a JSX tag.
func (f *jsFile) regexAt(i int) bool {
	if i > 0 && f.code[i-1] == '<' {
		return false
	}
	j := i - 1
	for j >= 0 && strings.IndexByte(" \t\r\n", f.code[j]) >= 0 {
		j--
	}
	if j < 0 {
		return true
	}
	if isIdentByte(f.code[j]) {
		k := j
		for k >= 0 && isIdentByte(f.code[k]) {
			k--
		}
		return regexWords[string(f.code[k+1:j+1])]
	}
	return strings.IndexByte("(,=:[!&|?{};+-*%<>~^", f.code[j]) >= 0
}

// skipRegex returns the offset after the regex literal that starts at i,
// flags included, or the end of the line for an unterminated one.
func skipRegex(src []byte, i int) int {
	inClass := false
	j := i + 1
	for ; j < len(src) && src[j] != '\n'; j++ {
		switch c := src[j]; {
		case c == '\\':
			j++
		case c == '[':
			inClass = true
		case c == ']':
			inClass = false
		case c == '/' && !inClass:
			j++
			for j < len(src) && isIdentByte(src[j]) {
				j++
			}
			return j
		}
	}
	return j
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
