package router

import (
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"time"
	"unicode"
)

// nowFunc is swapped by tests.
var nowFunc = time.Now

func toStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

// funcMap builds the template function set. Pipelines pass the value last, so
// `{{ .slug | replace "-" " " | title }}` works.
//
//	lower s / upper s        case conversion
//	title s                  upper-case the first letter of each word
//	replace old new s        literal replace-all
//	reReplace re repl s      regexp replace-all ($1 style groups)
//	trunc n s                keep at most n characters (runes)
//	slug s                   lower-case, runs of non-alphanumerics become "-"
//	default d s              d when s is empty
//	first a b c...           first non-empty argument
//	pad n s                  left-pad s with zeros to n characters
//	now                      the current time
//	date layout t            format a time (Go layout) or unix seconds
//	trim s | trim cutset s   strip whitespace, or the given characters
func funcMap() template.FuncMap {
	return template.FuncMap{
		"lower": func(s any) string { return strings.ToLower(toStr(s)) },
		"upper": func(s any) string { return strings.ToUpper(toStr(s)) },
		"title": titleCase,
		"replace": func(old, repl string, s any) string {
			return strings.ReplaceAll(toStr(s), old, repl)
		},
		"reReplace": func(pat, repl string, s any) (string, error) {
			re, err := regexp.Compile(pat)
			if err != nil {
				return "", fmt.Errorf("reReplace: %w", err)
			}
			return re.ReplaceAllString(toStr(s), repl), nil
		},
		"trunc": func(n int, s any) string {
			r := []rune(toStr(s))
			if n < 0 {
				n = 0
			}
			if len(r) > n {
				r = r[:n]
			}
			return string(r)
		},
		"slug": slug,
		"default": func(d, s any) string {
			if v := toStr(s); v != "" {
				return v
			}
			return toStr(d)
		},
		"first": func(args ...any) string {
			for _, a := range args {
				if v := toStr(a); v != "" {
					return v
				}
			}
			return ""
		},
		"pad": func(n int, s any) string {
			v := toStr(s)
			if v == "" {
				return ""
			}
			if m := n - len([]rune(v)); m > 0 {
				v = strings.Repeat("0", m) + v
			}
			return v
		},
		"now": func() time.Time { return nowFunc() },
		"date": func(layout string, t any) (string, error) {
			switch x := t.(type) {
			case time.Time:
				return x.Format(layout), nil
			case int:
				return time.Unix(int64(x), 0).UTC().Format(layout), nil
			case int64:
				return time.Unix(x, 0).UTC().Format(layout), nil
			}
			return "", fmt.Errorf("date: cannot format %T", t)
		},
		"trim": func(args ...any) (string, error) {
			switch len(args) {
			case 1:
				return strings.TrimSpace(toStr(args[0])), nil
			case 2:
				return strings.Trim(toStr(args[1]), toStr(args[0])), nil
			}
			return "", fmt.Errorf("trim: want 1 or 2 arguments, got %d", len(args))
		},
	}
}

func titleCase(v any) string {
	var b strings.Builder
	start := true
	for _, r := range toStr(v) {
		isSpace := unicode.IsSpace(r)
		if start && unicode.IsLetter(r) {
			r = unicode.ToTitle(r)
		}
		start = isSpace
		b.WriteRune(r)
	}
	return b.String()
}

func slug(v any) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(toStr(v)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}
