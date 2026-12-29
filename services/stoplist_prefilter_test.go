package services

import (
	"strings"
	"testing"
)

// The prefilter may only drop a string no rule fires on. On these words it
// drops exactly those.
func TestPrefilterFollowsMain(t *testing.T) {
	const pipes = `
age:
  - alpha
  - /al(ef|if)/
sexual:
  - beta
name:
  - /(?i)gamma/
stopwords:
  - delta
main:
  - "{stopwords}"
  - "{age}+{sexual}|{name}"
`
	words := []string{"alpha", "alef", "beta", "gamma", "delta", "foo bar", "clean"}
	for name, y := range map[string]string{"main of pairs": noExceptFixture, "pipes": pipes, "except": exceptFixture} {
		s := mustStoplist(t, y)
		for set := range 1 << len(words) {
			var in []string
			for i, w := range words {
				if set&(1<<i) != 0 {
					in = append(in, w)
				}
			}
			str := strings.Join(in, " ")
			if got, want := s.pf.check(str), s.c.Check(str).Found; got != want {
				t.Errorf("%s: check(%q) = %v, the rules say %v", name, str, got, want)
			}
		}
	}
}

// What the prefilter can't read as the library does, it leaves to the full
// check.
func TestPrefilterFallsBack(t *testing.T) {
	const rest = "sexual:\n  - beta\nmain:\n  - \"{age}+{sexual}\"\n"
	for _, tc := range []struct{ name, yaml, hit string }{
		{"text in main", "age:\n  - alpha\n" + rest + "  - gamma\n", "gamma"},
		{"composite item", "age:\n  - alpha+one\n" + rest, "one alpha beta"},
		{"reference in a section", "a:\n  - alpha\nage:\n  - \"{a}\"\n  - one\n" + rest, "alpha beta"},
		{"regex for a section name", "age:\n  - alpha\n/x:\n  - one\n" + rest + "  - \"{age}+{/x}\"\n", "alpha"},
	} {
		s, err := newStoplistFromYaml([]byte(tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if s.pf != nil {
			t.Errorf("%s: the prefilter claims to follow these rules", tc.name)
		}
		if !s.checkRules(tc.hit).Found {
			t.Errorf("%s: %q passed", tc.name, tc.hit)
		}
	}
}

// These items match more, or other things, pasted into one RE2 regex as they
// are: under (?i), after an unclosed \Q, or with a letter RE2 doesn't know.
func TestPrefilterReadsItemsAsTheLibrary(t *testing.T) {
	s := mustStoplist(t, `
age:
  - /(^|[^a-z])cp(\W|[^a-z]|$)/
  - /[^A-Z]alpha/
  - //gamma/
  - /\Qdelta/
  - /\Qone\E/
  - /\p{Cyrillic}/
  - /(?i)eps\x{10d50}/
none: []
sexual:
  - beta
main:
  - "{age}+{sexual}"
  - "{none}"
`)
	for _, hit := range []string{"cp\u017f beta", "xalpha beta", "gamma beta", "delta beta", "one beta", "\u1c8a beta", "eps\U00010d70 beta"} {
		if !s.c.Check(hit).Found {
			t.Fatalf("the rules don't fire on %q", hit)
		}
		if !s.pf.check(hit) {
			t.Errorf("check(%q) = false", hit)
		}
	}
	if s.pf.check("beta") {
		t.Error("a section with no items fires")
	}
}

// An item with no end matches everything, so the service would refuse every
// torrent. It doesn't start with one.
func TestStoplistRefusesUnclosedItem(t *testing.T) {
	for _, item := range []string{"/alpha", "/alpha/i", `"{alpha"`, `""`} {
		if _, err := newStoplistFromYaml([]byte("age:\n  - one\n  - " + item + "\nmain:\n  - \"{age}\"\n")); err == nil {
			t.Errorf("%s: loaded", item)
		}
	}
}
