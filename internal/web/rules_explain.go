package web

import (
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// The test panel explains why a rule was chosen. The router answers with the
// rule's name, its captures and the path; the match conditions themselves are
// in the rule text, so this reads them from there and replays the router's
// first-match-wins walk: host (a glob), then path, url and title (regular
// expressions), each on the same subject the router uses. The explanation is
// shown only when its walk lands on the rule the router named, so it can
// never contradict the result beside it.

// ruleStep is one rule as the walk met it.
type ruleStep struct {
	Index   int // 1-based
	Name    string
	Default bool // no match block: it takes whatever reached it
	Hit     bool
	Conds   []matchCond // up to and including the first that failed
}

// matchCond is one match key tested against the sample page.
type matchCond struct {
	Key     string // host | path | url | title
	Pattern string
	Subject string // what it was tested on
	OK      bool
	Caps    []kv // named groups it captured
}

// Why is the first failing condition, for the skipped line.
func (s ruleStep) Why() *matchCond {
	for i := range s.Conds {
		if !s.Conds[i].OK {
			return &s.Conds[i]
		}
	}
	return nil
}

type explainDoc struct {
	Rules []struct {
		Name  string `yaml:"name"`
		Match struct {
			Host  yaml.Node `yaml:"host"`
			Path  string    `yaml:"path"`
			URL   string    `yaml:"url"`
			Title string    `yaml:"title"`
		} `yaml:"match"`
	} `yaml:"rules"`
}

// explainRules walks the rules for pageURL and title. It returns the steps up
// to and including the first rule that holds, or nil when the text or the URL
// cannot be read (the router's own error is shown then).
func explainRules(text, pageURL, title string) []ruleStep {
	var doc explainDoc
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil || len(doc.Rules) == 0 {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(pageURL))
	if err != nil || u.Host == "" {
		return nil
	}
	host, full := strings.ToLower(u.Hostname()), u.String()
	var steps []ruleStep
	for i, r := range doc.Rules {
		st := ruleStep{Index: i + 1, Name: r.Name, Hit: true}
		var globs []string
		switch r.Match.Host.Kind {
		case yaml.ScalarNode:
			globs = []string{r.Match.Host.Value}
		case yaml.SequenceNode:
			for _, n := range r.Match.Host.Content {
				globs = append(globs, n.Value)
			}
		}
		if len(globs) > 0 {
			c := matchCond{Key: "host", Pattern: strings.Join(globs, ", "), Subject: host}
			for _, g := range globs {
				if hostGlob(strings.ToLower(strings.TrimSpace(g)), host) {
					c.OK = true
					break
				}
			}
			st.Conds = append(st.Conds, c)
			st.Hit = c.OK
		}
		for _, k := range []struct{ key, pat, subject string }{{"path", r.Match.Path, u.Path}, {"url", r.Match.URL, full}, {"title", r.Match.Title, title}} {
			if !st.Hit || k.pat == "" {
				continue
			}
			c := matchCond{Key: k.key, Pattern: k.pat, Subject: k.subject}
			if re, err := regexp.Compile(k.pat); err == nil {
				if m := re.FindStringSubmatch(k.subject); m != nil {
					c.OK = true
					for gi, name := range re.SubexpNames() {
						if name != "" {
							c.Caps = append(c.Caps, kv{name, m[gi]})
						}
					}
				}
			}
			st.Conds = append(st.Conds, c)
			st.Hit = c.OK
		}
		st.Default = len(globs) == 0 && r.Match.Path == "" && r.Match.URL == "" && r.Match.Title == ""
		steps = append(steps, st)
		if st.Hit {
			return steps
		}
	}
	return steps
}

// hostGlob is the router's host match: * spans any run of characters, and a
// leading "*." also matches the bare domain. (router.HostGlob; a test holds
// the two together, since the router imports this package and cannot be imported here.)
func hostGlob(pattern, host string) bool {
	if ok, _ := path.Match(pattern, host); ok {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		ok, _ := path.Match(pattern[2:], host)
		return ok
	}
	return false
}

// ruleErrorLine finds the line a rule-file error points at: "(line 14)" in a
// rule error, "line 5" in a YAML syntax error. Zero when it names none.
var ruleErrorLine = regexp.MustCompile(`\(line (\d+)\)|\bline (\d+)\b`)

func errorLine(msg string) int {
	m := ruleErrorLine.FindStringSubmatch(msg)
	if m == nil {
		return 0
	}
	for _, g := range m[1:] {
		if g != "" {
			n, _ := strconv.Atoi(g)
			return n
		}
	}
	return 0
}
