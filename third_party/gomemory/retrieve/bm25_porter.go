package retrieve

import "strings"

// English function words are removed before stemming. Content words such as
// "not" are retained because negation can change a memory's meaning.
var englishStopWords = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields("a an the and or but if then else when where why how what which who whom whose this that these those am is are was were be been being do does did doing have has had having of to in on at by for from with as into through during before after above below between out up down over under again further once here there all any both each few more most other some such only own same so than too very can will just should now i me my myself we our ours ourselves you your yours yourself yourselves he him his himself she her hers herself it its itself they them their theirs themselves s t d ll m re ve") {
		m[s] = true
	}
	return m
}()

// porter implements the original English Porter algorithm, steps 1a through 5b.
// It deliberately leaves non-ASCII tokens unchanged, rather than corrupting
// Unicode or pretending to provide language-specific segmentation.
func porter(word string) string {
	if len(word) < 3 {
		return word
	}
	for _, r := range word {
		if r < 'a' || r > 'z' {
			return word
		}
	}
	w := word
	var cons func(string, int) bool
	cons = func(s string, i int) bool {
		switch s[i] {
		case 'a', 'e', 'i', 'o', 'u':
			return false
		case 'y':
			return i == 0 || !cons(s, i-1)
		default:
			return true
		}
	}
	measure := func(s string) int {
		m := 0
		v := false
		for i := 0; i < len(s); i++ {
			if !cons(s, i) {
				v = true
			} else if v {
				m++
				v = false
			}
		}
		return m
	}
	vowel := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if !cons(s, i) {
				return true
			}
		}
		return false
	}
	double := func(s string) bool { n := len(s); return n >= 2 && s[n-1] == s[n-2] && cons(s, n-1) }
	cvc := func(s string) bool {
		n := len(s)
		if n < 3 {
			return false
		}
		c := s[n-1]
		return cons(s, n-1) && !cons(s, n-2) && cons(s, n-3) && c != 'w' && c != 'x' && c != 'y'
	}
	// 1a
	switch {
	case strings.HasSuffix(w, "sses"):
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "ies"):
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "ss"):
	case strings.HasSuffix(w, "s"):
		w = w[:len(w)-1]
	}
	// 1b
	if strings.HasSuffix(w, "eed") {
		stem := w[:len(w)-3]
		if measure(stem) > 0 {
			w = w[:len(w)-1]
		}
	} else {
		removed := false
		for _, suffix := range []string{"ed", "ing"} {
			if strings.HasSuffix(w, suffix) {
				stem := w[:len(w)-len(suffix)]
				if vowel(stem) {
					w = stem
					removed = true
				}
				break
			}
		}
		if removed {
			switch {
			case strings.HasSuffix(w, "at"), strings.HasSuffix(w, "bl"), strings.HasSuffix(w, "iz"):
				w += "e"
			case double(w):
				last := w[len(w)-1]
				if last != 'l' && last != 's' && last != 'z' {
					w = w[:len(w)-1]
				}
			case measure(w) == 1 && cvc(w):
				w += "e"
			}
		}
	}
	// 1c
	if strings.HasSuffix(w, "y") && vowel(w[:len(w)-1]) {
		w = w[:len(w)-1] + "i"
	}
	replace := func(rules [][2]string, min int) {
		for _, rule := range rules {
			if strings.HasSuffix(w, rule[0]) {
				stem := w[:len(w)-len(rule[0])]
				if measure(stem) > min {
					w = stem + rule[1]
				}
				return
			}
		}
	}
	// 2, ordered longest suffix first to avoid partial matching.
	replace([][2]string{{"ational", "ate"}, {"tional", "tion"}, {"enci", "ence"}, {"anci", "ance"}, {"izer", "ize"}, {"abli", "able"}, {"alli", "al"}, {"entli", "ent"}, {"eli", "e"}, {"ousli", "ous"}, {"ization", "ize"}, {"ation", "ate"}, {"ator", "ate"}, {"alism", "al"}, {"iveness", "ive"}, {"fulness", "ful"}, {"ousness", "ous"}, {"aliti", "al"}, {"iviti", "ive"}, {"biliti", "ble"}}, 0)
	// 3
	replace([][2]string{{"icate", "ic"}, {"ative", ""}, {"alize", "al"}, {"iciti", "ic"}, {"ical", "ic"}, {"ful", ""}, {"ness", ""}}, 0)
	// 4
	for _, suffix := range []string{"al", "ance", "ence", "er", "ic", "able", "ible", "ant", "ement", "ment", "ent", "ion", "ou", "ism", "ate", "iti", "ous", "ive", "ize"} {
		if strings.HasSuffix(w, suffix) {
			stem := w[:len(w)-len(suffix)]
			ok := suffix != "ion" || (len(stem) > 0 && (stem[len(stem)-1] == 's' || stem[len(stem)-1] == 't'))
			if ok && measure(stem) > 1 {
				w = stem
			}
			break
		}
	}
	// 5a and 5b
	if strings.HasSuffix(w, "e") {
		stem := w[:len(w)-1]
		m := measure(stem)
		if m > 1 || (m == 1 && !cvc(stem)) {
			w = stem
		}
	}
	if strings.HasSuffix(w, "ll") && measure(w) > 1 {
		w = w[:len(w)-1]
	}
	return w
}
