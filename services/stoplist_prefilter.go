package services

import (
	"os"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"

	"github.com/pkg/errors"
	gore2 "github.com/wasilibs/go-re2"
	sl "github.com/webtor-io/stoplist"
	"gopkg.in/yaml.v3"
)

// prefilter is an early-reject check that runs combined regexes over a
// normalised data string: first one of every pattern in the stoplist YAML,
// then, if that matches, one per section.
//
// Hot path optimisation. The underlying github.com/webtor-io/stoplist
// library does a separate FindIndex / strings.Index pass per rule (~387 per
// data string). Most pull requests on legitimate torrents hit ZERO rules, so
// we want the negative case to be cheap. One RE2 evaluation over a fused
// alternation is sub-millisecond regardless of rule count — RE2 builds a DFA
// that walks the input in a single pass.
//
// The regex of everything is not enough. Some torrents match one pattern in
// most of their paths: a number that could be an age will do. One of 38,746
// files took 32 s, longer than any caller waits. So the strings it passes are
// checked against `main` by section: a line `{a}+{b}|{c}` can fire only if a
// matches, and b or c does.
//
// On a hit we hand off to the full library Check, which decides and gives the
// matching rule's Stack for Prometheus label fidelity.
type prefilter struct {
	re       *gore2.Regexp
	sections []*gore2.Regexp
	// The lines of main, each an AND of ORs of indexes in sections.
	lines [][][]int
}

// newPrefilter builds the prefilter from the stoplist YAML at `path`.
// Returns (nil, nil) for an empty path.
func newPrefilter(path string) (*prefilter, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read stoplist for prefilter %q", path)
	}
	return newPrefilterFromYaml(raw)
}

// Not {/a}: the library takes that for a regex with no end.
var sectionRef = regexp.MustCompile(`^\{([^{}/][^{}]*)\}$`)

// newPrefilterFromYaml builds the prefilter from stoplist YAML bytes
// already in hand. A false from the prefilter is final, so it has to read the
// rules exactly as the library does. It returns an error for the ones it
// can't: main has more than references to sections, or an item of a section
// is a reference, several patterns, or none.
//
// Only the sections main refers to count. The `except` entries are release
// markers that DISCARD a stopwords hit (see Stoplist.checkNormalized), so
// with them every FLAC rip would pay for the full tree. The same goes for
// `mask`.
func newPrefilterFromYaml(raw []byte) (*prefilter, error) {
	var sections map[string][]string
	if err := yaml.Unmarshal(raw, &sections); err != nil {
		return nil, errors.Wrap(err, "failed to parse stoplist yaml for prefilter")
	}
	p := &prefilter{}
	index := map[string]int{}
	var exprs []string
	for n, line := range sections[stoplistMainKey] {
		var and [][]int
		for _, term := range strings.Split(line, "+") {
			var or []int
			for _, ref := range strings.Split(term, "|") {
				m := sectionRef.FindStringSubmatch(ref)
				if m == nil {
					return nil, errors.Errorf("stoplist main line %d is not only references", n)
				}
				i, ok := index[m[1]]
				if !ok {
					expr, err := sectionExpr(sections[m[1]])
					if err != nil {
						return nil, errors.Wrapf(err, "stoplist section %q", m[1])
					}
					re, err := gore2.Compile(expr)
					if err != nil {
						// Not err: it quotes the rules, and this is logged.
						return nil, errors.Errorf("stoplist section %q doesn't compile", m[1])
					}
					i = len(exprs)
					index[m[1]] = i
					exprs = append(exprs, expr)
					p.sections = append(p.sections, re)
				}
				or = append(or, i)
			}
			and = append(and, or)
		}
		p.lines = append(p.lines, and)
	}
	re, err := gore2.Compile(strings.Join(exprs, "|"))
	if err != nil {
		return nil, errors.New("the stoplist sections don't compile together")
	}
	p.re = re
	return p, nil
}

// sectionExpr is a regex that matches what any item of a section does. The
// strings are lowercase already and the library minds case, so it does too:
// under (?i) a class like [^a-z] would match less.
func sectionExpr(items []string) (string, error) {
	if len(items) == 0 {
		return `[^\x00-\x{10FFFF}]`, nil // matches nothing
	}
	var alts []string
	for n, item := range items {
		lx := sl.ParseLine(item)
		if len(lx) != 1 || item[0] == '{' {
			return "", errors.Errorf("item %d is not one text or /regex/", n)
		}
		alt := lx[0].Value
		if item[0] != '/' {
			alt = regexp.QuoteMeta(alt)
		}
		// As Go reads it, written out: RE2 knows fewer letters, and an
		// unclosed \Q would quote the items after it.
		re, err := syntax.Parse(alt, syntax.Perl)
		if err != nil {
			return "", errors.Errorf("item %d is not a regex", n)
		}
		spellCases(re)
		// Wrapping in (?:) isolates the alt from neighbours' anchors.
		alts = append(alts, "(?:"+re.String()+")")
	}
	return strings.Join(alts, "|"), nil
}

// spellCases lists every case of the letters that re matches in any: RE2 knows
// fewer pairs than Go. Go also writes [ab] this way when b is a's other case.
func spellCases(re *syntax.Regexp) {
	for _, sub := range re.Sub {
		spellCases(sub)
	}
	if re.Op != syntax.OpLiteral || re.Flags&syntax.FoldCase == 0 {
		return
	}
	letters := slices.Clone(re.Rune) // re.Rune may point into re
	*re = syntax.Regexp{Op: syntax.OpConcat}
	for _, r := range letters {
		cases := &syntax.Regexp{Op: syntax.OpCharClass, Rune: []rune{r, r}}
		for c := unicode.SimpleFold(r); c != r; c = unicode.SimpleFold(c) {
			cases.Rune = append(cases.Rune, c, c)
		}
		re.Sub = append(re.Sub, cases)
	}
}

// check returns false when no rule can fire on the normalised data string.
// Caller MUST run the full sl.Checker on a true to confirm composite-rule
// fire and to extract the Stack label.
func (p *prefilter) check(s string) bool {
	if p == nil {
		// No prefilter configured — assume hit (caller will run the
		// full check). This is a safe fall-through.
		return true
	}
	if !p.re.MatchString(s) {
		return false
	}
	// Lines share sections. Each is matched once at most.
	const no, yes = 1, 2
	known := make([]int8, len(p.sections))
	match := func(i int) bool {
		if known[i] == 0 {
			known[i] = no
			if p.sections[i].MatchString(s) {
				known[i] = yes
			}
		}
		return known[i] == yes
	}
	return slices.ContainsFunc(p.lines, func(and [][]int) bool {
		return !slices.ContainsFunc(and, func(or []int) bool { return !slices.ContainsFunc(or, match) })
	})
}
