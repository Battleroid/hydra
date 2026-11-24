package web_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/router"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// The Rules page documents what the router accepts. These tests read the
// router's own source, so a function, a variable or a key added there fails
// here until the page says so.

func refNames(refs []web.RuleRef, trim string) []string {
	var out []string
	for _, r := range refs {
		out = append(out, strings.TrimPrefix(r.Name, trim))
	}
	slices.Sort(out)
	return out
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRuleFuncsMatchRouterFuncMap(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../router/funcs.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	ast.Inspect(f, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "funcMap" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok {
				if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "FuncMap" {
					for _, e := range lit.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if s, err := strconv.Unquote(kv.Key.(*ast.BasicLit).Value); err == nil {
								keys = append(keys, s)
							}
						}
					}
				}
			}
			return true
		})
		return false
	})
	slices.Sort(keys)
	if len(keys) < 10 {
		t.Fatalf("found only %d functions in funcs.go: %v", len(keys), keys)
	}
	if got := refNames(web.RuleFuncs(), ""); !slices.Equal(got, keys) {
		t.Errorf("the Rules page documents the functions %v\nthe router's FuncMap has %v", got, keys)
	}
	for _, f := range web.RuleFuncs() {
		if f.Usage == "" || f.Summary == "" {
			t.Errorf("function %q lacks a usage or a summary", f.Name)
		}
	}
}

func TestRuleKeysMatchRouter(t *testing.T) {
	src := readFile(t, "../router/rules.go")
	calls := regexp.MustCompile(`checkKeys\(n, ([^)]*)\)`).FindAllStringSubmatch(src, -1)
	list := func(s string) []string {
		var out []string
		for _, q := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(s, -1) {
			out = append(out, q[1])
		}
		slices.Sort(out)
		return out
	}
	var matchKeys, ruleKeys []string // the call that lists "host" is the match block's; the one with "name" is a rule's
	for _, c := range calls {
		switch l := list(c[1]); {
		case slices.Contains(l, "host"):
			matchKeys = l
		case slices.Contains(l, "name"):
			ruleKeys = l
		}
	}
	if matchKeys == nil || ruleKeys == nil {
		t.Fatalf("could not find the checkKeys calls for the match block and for a rule in rules.go: %v", calls)
	}
	if got, want := refNames(web.RuleMatchKeys(), ""), matchKeys; !slices.Equal(got, want) {
		t.Errorf("match keys documented %v, the router accepts %v", got, want)
	}
	if got, want := refNames(web.RuleKeys(), ""), ruleKeys; !slices.Equal(got, want) {
		t.Errorf("rule keys documented %v, the router accepts %v (add the new key to RuleKeys in rules_help.go, at the POOL KEY comment)", got, want)
	}
}

func TestRuleVarsMatchRouter(t *testing.T) {
	documented := refNames(web.RuleVars(), ".")
	for _, n := range documented { // .query.NAME is documented once, as .query
		if base, _, ok := strings.Cut(n, "."); ok {
			documented = append(documented, base)
		}
	}
	// The built-ins phase 1 sets.
	var builtin []string
	for _, m := range regexp.MustCompile(`\bv\["(\w+)"\]\s*=`).FindAllStringSubmatch(readFile(t, "../router/rules.go"), -1) {
		builtin = append(builtin, m[1])
	}
	for _, name := range builtin {
		if !slices.Contains(documented, name) {
			t.Errorf("rules.go sets the variable %q; the Rules page does not document it", name)
		}
	}
	if len(builtin) < 7 {
		t.Errorf("found only %v in rules.go", builtin)
	}
	// Everything the example file's own reference block lists.
	ex := readFile(t, "../../deploy/rules.example.yaml")
	head, _, _ := strings.Cut(ex, "\nrules:")
	for _, m := range regexp.MustCompile(`\{\{\s*\.(\w+)`).FindAllStringSubmatch(head, -1) {
		if !slices.Contains(documented, m[1]) {
			t.Errorf("rules.example.yaml lists the variable .%s; the Rules page does not document it", m[1])
		}
	}
	// And what the page documents, the example file knows or the router sets.
	known := head + readFile(t, "../router/rules.go")
	for _, n := range documented {
		if n == "NAME" || n == "query.NAME" {
			continue
		}
		if !strings.Contains(known, "."+n) && !strings.Contains(known, `"`+n+`"`) {
			t.Errorf("the Rules page documents .%s, which neither the router nor the example file mentions", n)
		}
	}
}

func TestRuleSnippetsWorkInTheRouter(t *testing.T) {
	for _, s := range web.RuleSnippets() {
		var indented []string
		for _, l := range strings.Split(s.YAML, "\n") {
			indented = append(indented, "  "+l)
		}
		file := "rules:\n" + strings.Join(indented, "\n") + "\n  - name: default\n    dest: '{{ .domain }}/{{ .title }}.{{ .ext }}'\n"
		rs, err := router.Parse([]byte(file))
		if err != nil {
			t.Errorf("snippet %s does not parse: %v", s.ID, err)
			continue
		}
		u, _ := url.Parse(s.SampleURL)
		m, err := rs.Match(u, s.SampleTitle, nil)
		if err != nil {
			t.Errorf("snippet %s: %v", s.ID, err)
			continue
		}
		if want := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(s.YAML, "\n", 2)[0], "- name:")); m.Rule != want {
			t.Errorf("snippet %s: its sample matched rule %q, want %q", s.ID, m.Rule, want)
			continue
		}
		got, err := m.Render(map[string]string{"ext": "mp4"})
		if err != nil || got != s.Path {
			t.Errorf("snippet %s renders %q (%v), want %q", s.ID, got, err, s.Path)
		}
	}
	if len(web.RuleSnippets()) < 3 {
		t.Error("the page needs a by-domain, a path-capture and a title-capture example")
	}
}

func TestHostGlobCopyMatchesRouter(t *testing.T) {
	for _, p := range []string{"*.x.com", "x.com", "*", "a*.x.com", "*.co.uk", "ex?mple.com", "[ab].x.com", "*.example.com", "video.*"} {
		for _, h := range []string{"x.com", "a.x.com", "a.b.x.com", "nx.com", "ab.x.com", "bbc.co.uk", "example.com", "www.example.com", "example.com", "video.example.org", ""} {
			if got, want := web.HostGlobCopy(p, h), router.HostGlob(p, h); got != want {
				t.Errorf("hostGlob(%q, %q) = %v, the router says %v", p, h, got, want)
			}
		}
	}
}

// The walk must land on the rule the router picks, for the example file and
// pages that hit each of its rules, miss all of them, or have no title.
func TestExplainAgreesWithRouter(t *testing.T) {
	text := readFile(t, "../../deploy/rules.example.yaml")
	rs, err := router.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ url, title string }{
		{"https://www.example.com/videos/some-slug---a-b---48213.html", "x"},
		{"https://example.com/videos/other.html", "x"},
		{"https://www.example.org/play/7", "Some Show - 07"},
		{"https://www.example.org/play/7", "no episode number"},
		{"https://a.example.net/x", "Show - 1"},
		{"https://shop.coursehost.test/c/1", ""},
		{"https://news.example.com/a/1", "News"},
		{"https://HOST.Example.COM:8080/Q?a=b", "T"},
	}
	var order []string
	for _, r := range rs.Rules {
		order = append(order, r.Name)
	}
	for _, c := range cases {
		u, _ := url.Parse(c.url)
		m, err := rs.Match(u, c.title, nil)
		if err != nil {
			t.Fatal(err)
		}
		name, skipped, ok := web.ExplainWinner(text, c.url, c.title)
		if !ok || name != m.Rule {
			t.Errorf("%s %q: the walk says %q (ok %v), the router %q", c.url, c.title, name, ok, m.Rule)
		}
		if want := slices.Index(order, m.Rule); skipped != want {
			t.Errorf("%s: skipped %d rules, want %d", c.url, skipped, want)
		}
	}
	if _, _, ok := web.ExplainWinner("rules: [", "https://x.test/", ""); ok {
		t.Error("explained unreadable YAML")
	}
	if _, _, ok := web.ExplainWinner(text, "not a url", ""); ok {
		t.Error("explained a bad URL")
	}
}

func TestErrorLine(t *testing.T) {
	for msg, want := range map[string]int{
		`rules: rule #2 "episodes" (line 14): match.title: error parsing regexp`: 14,
		`rules: line 5: did not find expected key`:                               5,
		`rules: no rules; a final rule with no match (the default) is required`:  0,
		`rules: rule #3 "x": dest is required`:                                   0,
		``:                                                                       0,
	} {
		if got := web.ErrorLine(msg); got != want {
			t.Errorf("errorLine(%q) = %d, want %d", msg, got, want)
		}
	}
	// The router's own messages carry a line the page can find.
	_, err := router.Parse([]byte("rules:\n  - name: a\n    match:\n      title: '('\n    dest: x\n  - name: default\n    dest: y\n"))
	if err == nil || web.ErrorLine(err.Error()) != 2 {
		t.Errorf("router error %v; want a line, 2 (the rule)", err)
	}
}

// The page and its test panel, on the real router and the example rule file.
func TestRulesPageGuidanceOnTheRealRouter(t *testing.T) {
	src := readFile(t, "../../deploy/rules.example.yaml")
	p := t.TempDir() + "/rules.yaml"
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, err := router.NewEngine(p)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, func(d *web.Deps) { d.Rules = eng })
	e.login()

	_, body := e.get("/rules", nil)
	mustContain(t, "guidance", body, "How a rule is chosen", "first", "default", "Reference: match keys, variables and functions", "Wrap lines", `data-rules-wrap`)
	for _, f := range web.RuleFuncs() {
		mustContain(t, "function "+f.Name, body, f.Usage)
	}
	for _, s := range web.RuleSnippets() {
		mustContain(t, "snippet "+s.ID, body, `data-rules-snippet="`+s.ID+`"`)
	}

	hx := map[string]string{"HX-Request": "true"}
	preview := func(text, page, title string) string {
		_, b := e.post("/rules/preview", url.Values{"text": {text}, "url": {page}, "title": {title}, "ext": {"mp4"}}, hx)
		return b
	}
	// A rule that matched: which keys held, what they captured, where it files.
	b := preview(src, "https://www.example.com/videos/some-slug---a-b---48213.html", "")
	mustContain(t, "videos", b, "rule 1 matched", "videos", "host", "*.example.com", "path", "slug = some-slug", "id = 48213", "videos/example/", "[48213].mp4", "48213")
	// A page nothing matched: the default takes it, and the skipped rules say why.
	b = preview(src, "https://news.example.com/a/1", "News")
	mustContain(t, "default", b, "default rule", "the default took it", "skipped", "does not match", "news.example.com", "example.com/")
	if strings.Contains(b, "rule 1 matched") {
		t.Error("the default was reported as a numbered match")
	}
	// A broken rule: the message, the line, and a button to go there.
	bad := strings.Replace(src, `title: '^(?P<show>.+?)\s+-\s+(?P<ep>\d+)$'`, `title: '(unclosed'`, 1)
	b = preview(bad, "https://news.example.com/a/1", "News")
	mustContain(t, "error", b, "data-rules-error", "Cannot test: line ", "data-goto-line=", "episodes", "regexp")
	// A save that fails marks the line in the page itself.
	res, body := e.post("/rules", url.Values{"text": {bad}}, nil)
	if res.StatusCode != 400 {
		t.Fatalf("save of a broken file: %d", res.StatusCode)
	}
	mustContain(t, "saved error", body, "The rules were not saved", `data-err-line="`)
}
