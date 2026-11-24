// Package router decides where a download lands under the library root and
// what it is called, from a YAML rule file and a Go-template destination.
//
// Two phases: Rules.Match runs before extraction (rule, captures, proxy,
// quality, overwrite) and Match.Render runs after, once ext/height/etc are
// known. Every rendered path is sanitised and sandboxed under the root.
package router

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"golang.org/x/net/publicsuffix"
	"gopkg.in/yaml.v3"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// DefaultRoot is the library root when neither the file nor HYDRA_LIBRARY
// names one.
const DefaultRoot = "/downloads"

// Error is a rule-file validation error with as much location as is known.
type Error struct {
	Index int    // 1-based rule number, 0 when not about a rule
	Rule  string // rule name, if known
	Line  int    // 1-based YAML line, 0 if unknown
	Msg   string
}

// Unwrap lets callers map a rejected rule file to core.ErrInvalid (HTTP 400).
func (e *Error) Unwrap() error { return core.ErrInvalid }

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("rules")
	if e.Index > 0 {
		fmt.Fprintf(&b, ": rule #%d", e.Index)
		if e.Rule != "" {
			fmt.Fprintf(&b, " %q", e.Rule)
		}
	}
	if e.Line > 0 {
		fmt.Fprintf(&b, " (line %d)", e.Line)
	}
	b.WriteString(": " + e.Msg)
	return b.String()
}

// Rules is a parsed, validated rule set. It is immutable and safe for
// concurrent use.
type Rules struct {
	Root      string // library root, HYDRA_LIBRARY applied
	Overwrite string // default overwrite policy
	Rules     []*Rule
}

// Rule is one entry of the rule file.
type Rule struct {
	Name      string
	Line      int
	Hosts     []string
	Path      *regexp.Regexp
	URL       *regexp.Regexp
	Title     *regexp.Regexp
	Dest      string
	Proxy     string
	Pool      string // "" (inherit HYDRA_POOL_DEFAULT) | off | single | spread
	Direct    string // "" (inherit the pool.direct setting) | never | fallback | mix
	Quality   core.Quality
	Overwrite string

	tmpl   *template.Template
	fields []string // top-level template fields, pre-seeded to "" when unset
}

// HasMatch reports whether the rule has any match condition.
func (r *Rule) HasMatch() bool {
	return len(r.Hosts) > 0 || r.Path != nil || r.URL != nil || r.Title != nil
}

// ---- YAML schema ----

type stringList []string

func (s *stringList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*s = []string{n.Value}
		return nil
	case yaml.SequenceNode:
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*s = l
		return nil
	}
	return fmt.Errorf("line %d: want a string or a list of strings", n.Line)
}

type matchDoc struct {
	Host  stringList `yaml:"host"`
	Path  string     `yaml:"path"`
	URL   string     `yaml:"url"`
	Title string     `yaml:"title"`
}

func (m *matchDoc) UnmarshalYAML(n *yaml.Node) error {
	if err := checkKeys(n, "host", "path", "url", "title"); err != nil {
		return err
	}
	type plain matchDoc
	return n.Decode((*plain)(m))
}

type ruleDoc struct {
	Name    string   `yaml:"name"`
	Match   matchDoc `yaml:"match"`
	Dest    string   `yaml:"dest"`
	Proxy   string   `yaml:"proxy"`
	Pool    string   `yaml:"pool"`
	Direct  string   `yaml:"direct"`
	Quality struct {
		MaxHeight int  `yaml:"maxHeight"`
		HighFPS   bool `yaml:"highFps"`
	} `yaml:"quality"`
	Overwrite string `yaml:"overwrite"`
	line      int
}

func (r *ruleDoc) UnmarshalYAML(n *yaml.Node) error {
	if err := checkKeys(n, "name", "match", "dest", "proxy", "pool", "direct", "quality", "overwrite"); err != nil {
		return err
	}
	type plain ruleDoc
	if err := n.Decode((*plain)(r)); err != nil {
		return err
	}
	r.line = n.Line
	return nil
}

type fileDoc struct {
	Root     string `yaml:"root"`
	Defaults struct {
		Overwrite string `yaml:"overwrite"`
	} `yaml:"defaults"`
	Rules []ruleDoc `yaml:"rules"`
}

// checkKeys rejects unknown keys in a mapping node (typos like "desst" would
// otherwise silently produce a rule with no destination).
func checkKeys(n *yaml.Node, allowed ...string) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: expected a mapping", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		ok := false
		for _, a := range allowed {
			if k.Value == a {
				ok = true
			}
		}
		if !ok {
			return fmt.Errorf("line %d: unknown key %q (allowed: %s)", k.Line, k.Value, strings.Join(allowed, ", "))
		}
	}
	return nil
}

var yamlLine = regexp.MustCompile(`line (\d+)`)

func wrapYAML(err error) error {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	e := &Error{Msg: msg}
	if m := yamlLine.FindStringSubmatch(msg); m != nil {
		e.Line, _ = strconv.Atoi(m[1])
		e.Msg = strings.TrimSpace(strings.Replace(msg, m[0]+":", "", 1))
	}
	return e
}

// ---- parsing ----

// Load reads and parses a rule file.
func Load(file string) (*Rules, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse validates and compiles a rule file. HYDRA_LIBRARY, when set, overrides
// the file's root.
func Parse(data []byte) (*Rules, error) {
	var doc fileDoc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, wrapYAML(err)
	}

	rs := &Rules{Root: doc.Root, Overwrite: doc.Defaults.Overwrite}
	if env := os.Getenv("HYDRA_LIBRARY"); env != "" {
		rs.Root = env
	}
	if rs.Root == "" {
		rs.Root = DefaultRoot
	}
	if rs.Overwrite == "" {
		rs.Overwrite = core.OverwriteRename
	}
	if err := checkOverwrite(rs.Overwrite); err != nil {
		return nil, &Error{Msg: "defaults.overwrite: " + err.Error()}
	}
	if len(doc.Rules) == 0 {
		return nil, &Error{Msg: "no rules; a final rule with no match (the default) is required"}
	}

	seen := map[string]bool{}
	for i := range doc.Rules {
		d := &doc.Rules[i]
		fail := func(format string, a ...any) error {
			return &Error{Index: i + 1, Rule: d.Name, Line: d.line, Msg: fmt.Sprintf(format, a...)}
		}
		if d.Name == "" {
			return nil, fail("name is required")
		}
		if seen[d.Name] {
			return nil, fail("duplicate rule name")
		}
		seen[d.Name] = true
		r := &Rule{Name: d.Name, Line: d.line, Dest: d.Dest, Proxy: d.Proxy, Pool: strings.ToLower(strings.TrimSpace(d.Pool)),
			Direct: strings.ToLower(strings.TrimSpace(d.Direct)), Overwrite: d.Overwrite,
			Quality: core.Quality{MaxHeight: d.Quality.MaxHeight, HighFPS: d.Quality.HighFPS}}
		for _, h := range d.Match.Host {
			h = strings.ToLower(strings.TrimSpace(h))
			if h == "" {
				return nil, fail("match.host: empty pattern")
			}
			if _, err := path.Match(h, "x"); err != nil {
				return nil, fail("match.host %q: %v", h, err)
			}
			r.Hosts = append(r.Hosts, h)
		}
		for _, c := range []struct {
			field string
			src   string
			dst   **regexp.Regexp
		}{{"path", d.Match.Path, &r.Path}, {"url", d.Match.URL, &r.URL}, {"title", d.Match.Title, &r.Title}} {
			if c.src == "" {
				continue
			}
			re, err := regexp.Compile(c.src)
			if err != nil {
				return nil, fail("match.%s: %v", c.field, err)
			}
			*c.dst = re
		}
		if strings.TrimSpace(r.Dest) == "" {
			return nil, fail("dest is required")
		}
		t, err := template.New(r.Name).Option("missingkey=zero").Funcs(funcMap()).Parse(r.Dest)
		if err != nil {
			return nil, fail("dest: %v", strings.TrimPrefix(err.Error(), "template: "+r.Name+":"))
		}
		r.tmpl = t
		r.fields = topFields(t)
		if r.Overwrite != "" {
			if err := checkOverwrite(r.Overwrite); err != nil {
				return nil, fail("overwrite: %v", err)
			}
		}
		if r.Quality.MaxHeight < 0 {
			return nil, fail("quality.maxHeight must be >= 0")
		}
		if r.Proxy != "" {
			u, err := url.Parse(r.Proxy)
			if err != nil || u.Host == "" {
				return nil, fail("proxy %q: want a URL like socks5://host:1080", r.Proxy)
			}
			switch u.Scheme {
			case "socks5", "socks5h", "http", "https":
			default:
				return nil, fail("proxy scheme %q not supported (socks5, socks5h, http, https)", u.Scheme)
			}
		}
		switch r.Pool {
		case "", PoolOff, PoolSingle, PoolSpread:
		default:
			return nil, fail("pool %q: want off, single or spread", d.Pool)
		}
		switch r.Direct {
		case "", DirectNever, DirectFallback, DirectMix:
		default:
			return nil, fail("direct %q: want never, fallback or mix", d.Direct)
		}
		if r.Proxy != "" && r.Pool != "" && r.Pool != PoolOff {
			return nil, fail("proxy and pool: %s both choose the outbound route; keep one of them", r.Pool)
		}
		if !r.HasMatch() && i != len(doc.Rules)-1 {
			return nil, fail("a rule with no match must be last (it would shadow the rules after it)")
		}
		rs.Rules = append(rs.Rules, r)
	}
	if last := rs.Rules[len(rs.Rules)-1]; last.HasMatch() {
		return nil, &Error{Index: len(rs.Rules), Rule: last.Name, Line: last.Line,
			Msg: "the last rule must have no match: it is the default"}
	}
	return rs, nil
}

// Proxy pool modes for a rule's `pool:` key.
const (
	PoolOff    = "off"    // no pool: direct, or the rule's (or HYDRA_PROXY's) proxy
	PoolSingle = "single" // one pool proxy carries the whole job, resolve included
	PoolSpread = "spread" // the download's pieces spread over several pool proxies
)

// Direct-connection modes for a rule's `direct:` key: may a pool job use the
// server's own connection (or the rule's route)?
const (
	DirectNever    = "never"    // pool proxies only; the job fails when they do
	DirectFallback = "fallback" // what the proxies cannot carry goes direct
	DirectMix      = "mix"      // spread: the direct connection is one more carrier
)

func checkOverwrite(v string) error {
	switch v {
	case core.OverwriteRename, core.OverwriteReplace, core.OverwriteSkip:
		return nil
	}
	return fmt.Errorf("%q is not one of rename, overwrite, skip", v)
}

// topFields collects the first identifier of every field reference in t so
// unset ones can be seeded with "" (text/template prints "<no value>" for a
// missing key in a map[string]any even with missingkey=zero).
func topFields(t *template.Template) []string {
	set := map[string]bool{}
	var walk func(n parse.Node)
	walk = func(n parse.Node) {
		switch x := n.(type) {
		case *parse.ListNode:
			if x != nil {
				for _, c := range x.Nodes {
					walk(c)
				}
			}
		case *parse.ActionNode:
			walk(x.Pipe)
		case *parse.PipeNode:
			if x != nil {
				for _, c := range x.Cmds {
					walk(c)
				}
			}
		case *parse.CommandNode:
			for _, a := range x.Args {
				walk(a)
			}
		case *parse.VariableNode:
			if len(x.Ident) > 1 && x.Ident[0] == "$" {
				set[x.Ident[1]] = true
			}
		case *parse.FieldNode:
			if len(x.Ident) > 0 {
				set[x.Ident[0]] = true
			}
		case *parse.ChainNode:
			walk(x.Node)
		case *parse.IfNode:
			walkBranch(walk, &x.BranchNode)
		case *parse.RangeNode:
			walkBranch(walk, &x.BranchNode)
		case *parse.WithNode:
			walkBranch(walk, &x.BranchNode)
		case *parse.TemplateNode:
			walk(x.Pipe)
		}
	}
	if t.Tree != nil {
		walk(t.Root)
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	return out
}

func walkBranch(walk func(parse.Node), b *parse.BranchNode) {
	walk(b.Pipe)
	walk(b.List)
	walk(b.ElseList)
}

// ---- phase 1: match ----

// Match is the result of phase 1: the chosen rule and everything that is
// known before extraction.
type Match struct {
	Rule      string
	Captures  map[string]string
	Proxy     string       // per-rule outbound proxy, "" for none
	Pool      string       // per-rule pool mode; "" = inherit the global default
	Direct    string       // per-rule direct mode; "" = inherit the global setting
	Quality   core.Quality // per-rule limits; zero = best
	Overwrite string       // rule policy, else the file default
	Root      string       // library root the rendered path is relative to

	rule         *Rule
	vars         map[string]string
	query        map[string]string
	destOverride string
	nameOverride string
}

// Match picks the first rule whose conditions all hold. title and vars come
// from the client request; vars are the lowest-precedence template inputs
// (built-ins and captures win).
func (rs *Rules) Match(pageURL *url.URL, title string, vars map[string]string) (*Match, error) {
	if pageURL == nil {
		return nil, fmt.Errorf("%w: no page URL", core.ErrInvalid)
	}
	host := strings.ToLower(pageURL.Hostname())
	full := pageURL.String()
	for _, r := range rs.Rules {
		caps := map[string]string{}
		if !r.matches(host, pageURL, full, title, caps) {
			continue
		}
		return rs.newMatch(r, pageURL, host, title, vars, caps), nil
	}
	return nil, errors.New("router: no rule matched (is the default rule missing?)")
}

func (r *Rule) matches(host string, u *url.URL, full, title string, caps map[string]string) bool {
	if len(r.Hosts) > 0 {
		ok := false
		for _, g := range r.Hosts {
			if HostGlob(g, host) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for _, c := range []struct {
		re  *regexp.Regexp
		src string
	}{{r.Path, u.Path}, {r.URL, full}, {r.Title, title}} {
		if c.re == nil {
			continue
		}
		m := c.re.FindStringSubmatch(c.src)
		if m == nil {
			return false
		}
		for i, name := range c.re.SubexpNames() {
			if name != "" {
				caps[name] = m[i]
			}
		}
	}
	return true
}

// HostGlob matches host against a lower-case glob where * matches any run of
// characters (dots included). A leading "*." also matches the bare domain, so
// "*.x.com" matches "x.com" and "a.b.x.com".
func HostGlob(pattern, host string) bool {
	if ok, _ := path.Match(pattern, host); ok {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		ok, _ := path.Match(pattern[2:], host)
		return ok
	}
	return false
}

var digitRun = regexp.MustCompile(`\d{4,}`)

func (rs *Rules) newMatch(r *Rule, u *url.URL, host, title string, client map[string]string, caps map[string]string) *Match {
	v := make(map[string]string, len(client)+16)
	for k, val := range client {
		v[k] = val
	}
	domain := host
	if d, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		domain = d
	}
	v["host"] = host
	v["domain"] = domain
	v["path"] = u.Path
	v["url"] = u.String()
	v["title"] = title
	v["rule"] = r.Name
	v["id"] = ""
	if ids := digitRun.FindAllString(u.Path, -1); len(ids) > 0 {
		v["id"] = ids[len(ids)-1]
	}
	for k, val := range caps {
		v[k] = val
	}
	q := map[string]string{}
	for k, vals := range u.Query() {
		if len(vals) > 0 {
			q[k] = vals[0]
		}
	}
	ow := r.Overwrite
	if ow == "" {
		ow = rs.Overwrite
	}
	return &Match{Rule: r.Name, Captures: caps, Proxy: r.Proxy, Pool: r.Pool, Direct: r.Direct, Quality: r.Quality, Overwrite: ow,
		Root: rs.Root, rule: r, vars: v, query: q}
}

// WithOverrides returns a copy of m whose Render uses the request's Dest
// (relative directory) and Filename (stem) instead of the rule's. Both still
// go through the same sanitiser and sandbox.
func (m *Match) WithOverrides(dest, filename string) *Match {
	c := *m
	c.destOverride = dest
	c.nameOverride = filename
	return &c
}

// Vars returns the template variables known after phase 1 (query values are
// flattened as "query.<k>").
func (m *Match) Vars() map[string]string { return m.flatten(m.vars) }

func (m *Match) flatten(v map[string]string) map[string]string {
	out := make(map[string]string, len(v)+len(m.query))
	for k, val := range v {
		out[k] = val
	}
	for k, val := range m.query {
		out["query."+k] = val
	}
	return out
}

// ---- phase 2: render ----

// Render renders the destination, relative to the library root and
// slash-separated. extra carries what extraction learned (ext, width, height,
// duration, kind, job, title...); non-empty values override the phase-1 vars.
func (m *Match) Render(extra map[string]string) (string, error) {
	rel, _, err := m.RenderVars(extra)
	return rel, err
}

// RenderVars is Render that also returns the final variable set.
func (m *Match) RenderVars(extra map[string]string) (string, map[string]string, error) {
	vars := make(map[string]string, len(m.vars)+len(extra))
	for k, v := range m.vars {
		vars[k] = v
	}
	for k, v := range extra {
		if v != "" {
			vars[k] = v
		}
	}
	if _, ok := vars["ext"]; !ok {
		vars["ext"] = ""
	}
	vars["ext"] = cleanExt(vars["ext"])
	flat := m.flatten(vars)

	var dir []string
	var name string
	if m.destOverride != "" && m.nameOverride != "" {
		// Nothing for the template to decide; don't fail on it.
	} else {
		data := make(map[string]any, len(vars)+len(m.rule.fields)+1)
		for _, f := range m.rule.fields {
			data[f] = ""
		}
		for k, v := range vars {
			data[k] = v
		}
		data["query"] = m.query
		var b bytes.Buffer
		if err := m.rule.tmpl.Execute(&b, data); err != nil {
			return "", flat, fmt.Errorf("rule %q dest: %w", m.Rule, err)
		}
		rendered := b.String()
		cut := strings.LastIndexAny(rendered, `/\`)
		parts, err := splitPath(rendered[:max(cut, 0)])
		if err != nil {
			return "", flat, err
		}
		dir, name = parts, rendered[cut+1:]
	}
	if m.destOverride != "" {
		parts, err := splitPath(m.destOverride)
		if err != nil {
			return "", flat, err
		}
		dir = parts
	}
	if m.nameOverride != "" {
		name = m.nameOverride
	}
	// A filename is one segment: take the last piece of anything with
	// separators, and refuse "..".
	parts, err := splitPath(name)
	if err != nil {
		return "", flat, err
	}
	name = ""
	if len(parts) > 0 {
		name = parts[len(parts)-1]
	}

	ext := vars["ext"]
	stem := name
	if ext != "" && strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(ext)) {
		stem = name[:len(name)-len(ext)-1]
	}
	if strings.TrimRight(stem, ". ") == "" {
		stem = SanitizeSegment(vars["job"])
		if stem == "" {
			stem = "download"
		}
	}
	file := stem
	if ext != "" {
		file += "." + ext
	}
	file = SanitizeSegment(file)

	rel := strings.Join(append(dir, file), "/")
	if err := checkUnder(m.Root, rel); err != nil {
		return "", flat, err
	}
	return rel, flat, nil
}

// cleanExt reduces an extension to lower-case letters and digits (no dot).
func cleanExt(e string) string {
	e = strings.TrimLeft(strings.ToLower(e), ".")
	var b strings.Builder
	for _, r := range e {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return cutBytes(b.String(), 10)
}
