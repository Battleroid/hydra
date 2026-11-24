package web

// Seen from the web_test package only: the explain walk and the host glob,
// so tests can hold them to the real router.

// HostGlobCopy is the web package's copy of the router's host match.
var HostGlobCopy = hostGlob

// ExplainWinner reports which rule the explain walk lands on, how many rules
// it skipped on the way, and whether it reads the page at all.
func ExplainWinner(text, pageURL, title string) (name string, skipped int, ok bool) {
	steps := explainRules(text, pageURL, title)
	if len(steps) == 0 || !steps[len(steps)-1].Hit {
		return "", 0, false
	}
	return steps[len(steps)-1].Name, len(steps) - 1, true
}

// ErrorLine is errorLine.
var ErrorLine = errorLine
