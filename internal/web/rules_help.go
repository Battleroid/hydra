package web

// What the Rules page teaches. Every name here comes from the router, and the
// tests in rules_help_test.go keep the lists in step with it: the function
// names are compared with the FuncMap in internal/router/funcs.go, the
// variables with internal/router/rules.go and deploy/rules.example.yaml, and
// each snippet is parsed and matched by the real router.

// RuleRef is one entry of the reference: a key, a variable or a function.
type RuleRef struct {
	Name    string // what to write: host, .domain, trunc
	Usage   string // how it reads in a rule: "trunc n s"
	Summary string
	Example string // optional, a fragment of a rule
}

// RuleSnippet is a rule the "insert example" buttons add before the default
// rule. YAML is one list item with no indent; the page indents it to fit the
// file. SampleURL and SampleTitle fill the test panel so the rule matches.
type RuleSnippet struct {
	ID          string
	Title       string
	Summary     string
	YAML        string
	SampleURL   string
	SampleTitle string
	Path        string // what the sample renders to with ext "mp4"
}

// RuleMatchKeys are the keys of a rule's match block.
func RuleMatchKeys() []RuleRef {
	return []RuleRef{
		{Name: "host", Usage: "host: \"*.example.com\"", Summary: "A glob, or a list of globs, on the page's host (lower-case, no port). * matches any run of characters, and a leading *. also matches the bare domain: *.x.com matches x.com and a.b.x.com.", Example: "host: [example.org, \"*.example.net\"]"},
		{Name: "path", Usage: "path: '^/v/(?P<id>\\d+)'", Summary: "A Go regular expression on the URL path. Named groups, (?P<name>…), become variables you can use in dest.", Example: "path: '^/videos/(?P<slug>.+?)---(?P<id>\\d+)\\.html$'"},
		{Name: "url", Usage: "url: 'watch\\?v='", Summary: "A Go regular expression on the whole page URL, query string included."},
		{Name: "title", Usage: "title: '^(?P<show>.+) - (?P<ep>\\d+)$'", Summary: "A Go regular expression on the page title the client sent. Named groups work here too."},
	}
}

// RuleKeys are the keys of a rule.
func RuleKeys() []RuleRef {
	return []RuleRef{
		{Name: "name", Usage: "name: videos", Summary: "Required, and unique. Shown as the matched rule in the queue and in the test panel."},
		{Name: "match", Usage: "match: {…}", Summary: "The conditions above. Every key you give must hold. Leave it out on the last rule only: that is the default."},
		{Name: "dest", Usage: "dest: 'shows/{{ .show }}/{{ .title }}.{{ .ext }}'", Summary: "Required. A Go template for the path under the library root. Folders are made as needed, every piece is cleaned of characters a file system refuses, and the extension is added unless the name already ends with it."},
		{Name: "proxy", Usage: "proxy: socks5://vpn:1080", Summary: "Optional. An outbound proxy for everything the job fetches: a socks5, socks5h, http or https URL."},
		{Name: "quality", Usage: "quality: { maxHeight: 1080, highFps: false }", Summary: "Optional. Never pick a variant taller than maxHeight (0 means no limit); highFps lets variants above 31 frames per second win."},
		{Name: "overwrite", Usage: "overwrite: skip", Summary: "Optional. What to do when the destination exists: rename (add a number), overwrite, or skip. Without it the file's defaults.overwrite applies."},
		{Name: "pool", Usage: "pool: spread", Summary: "Optional. Use the proxy pool (Proxies page): off; single, one pool proxy for the page fetch and the whole download (for links tied to an IP); or spread, the file's ranges or segments split across several proxies. Without it HYDRA_POOL_DEFAULT applies. Cannot be combined with proxy."},
		{Name: "direct", Usage: "direct: fallback", Summary: "Optional, with pool. Whether this server's own connection may help: never, pool proxies only (the job fails when they do); fallback, pieces the proxies cannot carry go direct, and a job with no proxy to lease runs direct; or mix, in spread the direct connection is one more carrier next to the proxies. Without it the Direct connection setting applies (HYDRA_POOL_DIRECT, default fallback)."},
	}
}

// RuleFileKeys are the keys at the top of the file.
func RuleFileKeys() []RuleRef {
	return []RuleRef{
		{Name: "root", Usage: "root: /downloads", Summary: "The library root inside the container. The HYDRA_LIBRARY environment variable overrides it."},
		{Name: "defaults.overwrite", Usage: "defaults:\n  overwrite: rename", Summary: "The overwrite policy for rules that do not set their own."},
		{Name: "rules", Usage: "rules: […]", Summary: "The list, checked top to bottom. The first rule that matches wins."},
	}
}

// RuleVars are the variables a dest template can use.
func RuleVars() []RuleRef {
	return []RuleRef{
		{Name: ".host", Summary: "The page host, lower-case, no port.", Example: "en.example.com"},
		{Name: ".domain", Summary: "The registrable domain (the public suffix plus one label).", Example: "example.com"},
		{Name: ".path", Summary: "The URL path."},
		{Name: ".url", Summary: "The whole page URL."},
		{Name: ".title", Summary: "The page title the client sent."},
		{Name: ".query.NAME", Summary: "A query-string value, the first one given.", Example: "?v=abc gives .query.v = abc"},
		{Name: ".id", Summary: "A capture named id if the rule has one, else the last run of four or more digits in the path."},
		{Name: ".rule", Summary: "The name of the matching rule."},
		{Name: ".ext", Summary: "The output extension without the dot, from extraction.", Example: "mp4, mkv"},
		{Name: ".width", Summary: "Video width, from extraction."},
		{Name: ".height", Summary: "Video height, from extraction."},
		{Name: ".duration", Summary: "Duration, from extraction."},
		{Name: ".kind", Summary: "How the media is delivered: hls, dash or direct."},
		{Name: ".job", Summary: "The job id."},
		{Name: ".NAME", Summary: "Every named capture from a match regexp, and anything the client sent in its vars. A variable that is not set renders as an empty string."},
	}
}

// RuleFuncs are the template functions. The names must be the router's
// FuncMap keys, no more and no fewer (see the test).
func RuleFuncs() []RuleRef {
	return []RuleRef{
		{Name: "lower", Usage: "lower s", Summary: "Lower-case.", Example: `{{ .title | lower }}`},
		{Name: "upper", Usage: "upper s", Summary: "Upper-case.", Example: `{{ .ext | upper }}`},
		{Name: "title", Usage: "title s", Summary: "Upper-case the first letter of each word.", Example: `{{ .slug | replace "-" " " | title }}`},
		{Name: "replace", Usage: "replace old new s", Summary: "Replace every occurrence of old with new (plain text, not a pattern).", Example: `{{ .title | replace " - " " " }}`},
		{Name: "reReplace", Usage: "reReplace re repl s", Summary: "Replace every match of a regular expression; $1 style groups work in repl.", Example: `{{ .title | reReplace "\\s*\\[.*?\\]" "" }}`},
		{Name: "trunc", Usage: "trunc n s", Summary: "Keep at most n characters.", Example: `{{ .title | trunc 120 }}`},
		{Name: "slug", Usage: "slug s", Summary: "Lower-case, with runs of anything but letters and digits turned into a single dash.", Example: `{{ .show | slug }}`},
		{Name: "default", Usage: "default fallback s", Summary: "The fallback when s is empty.", Example: `{{ .title | default .id }}`},
		{Name: "first", Usage: "first a b c…", Summary: "The first argument that is not empty.", Example: `{{ first .title .id .job }}`},
		{Name: "pad", Usage: "pad n s", Summary: "Left-pad s with zeros to n characters.", Example: `{{ .ep | pad 2 }}   (7 gives 07)`},
		{Name: "now", Usage: "now", Summary: "The current time, for date.", Example: `{{ now | date "2006-01" }}`},
		{Name: "date", Usage: "date layout t", Summary: "Format a time with a Go layout (2006-01-02 is the reference day), or unix seconds.", Example: `{{ now | date "2006/01" }}`},
		{Name: "trim", Usage: "trim s   or   trim cutset s", Summary: "Strip white space from both ends, or strip the characters in cutset.", Example: `{{ .show | trim }}`},
	}
}

// RuleSnippets are the examples the page can insert.
func RuleSnippets() []RuleSnippet {
	return []RuleSnippet{
		{
			ID: "domain", Title: "By domain", Summary: "Everything from one site into its own folder, named by title.",
			YAML: `- name: example-site
  match:
    host: "*.example.com"
  dest: 'example/{{ .title | default .id | trunc 120 }}.{{ .ext }}'`,
			SampleURL: "https://www.example.com/watch/42", SampleTitle: "Sample clip", Path: "example/Sample clip.mp4",
		},
		{
			ID: "path", Title: "Capture from the path", Summary: "Pull a slug and an id out of the URL and tidy the slug into a name.",
			YAML: `- name: videos-by-slug
  match:
    host: "*.example.net"
    path: '^/videos/(?P<slug>.+?)-(?P<id>\d+)\.html$'
  dest: 'videos/{{ .slug | replace "-" " " | title }} [{{ .id }}].{{ .ext }}'`,
			SampleURL: "https://www.example.net/videos/big-buck-bunny-123456.html", SampleTitle: "", Path: "videos/Big Buck Bunny [123456].mp4",
		},
		{
			ID: "title", Title: "Capture from the title", Summary: "Read a show name and an episode number from the page title.",
			YAML: `- name: episodes
  match:
    host: "*.example.org"
    title: '^(?P<show>.+?)\s+-\s+(?P<ep>\d+)$'
  dest: 'shows/{{ .show | slug }}/{{ .show | trim }} E{{ .ep | pad 2 }}.{{ .ext }}'`,
			SampleURL: "https://www.example.org/play/7", SampleTitle: "Some Show - 7", Path: "shows/some-show/Some Show E07.mp4",
		},
		{
			ID: "quality", Title: "Limit quality, skip repeats", Summary: "Cap the height and leave files you already have alone.",
			YAML: `- name: small-and-once
  match:
    host: "*.example.io"
  dest: 'archive/{{ .domain }}/{{ .title | default .id | trunc 120 }}.{{ .ext }}'
  quality: { maxHeight: 720 }
  overwrite: skip`,
			SampleURL: "https://cdn.example.io/clips/9", SampleTitle: "A clip", Path: "archive/example.io/A clip.mp4",
		},
	}
}
