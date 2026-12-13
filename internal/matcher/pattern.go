package matcher

import (
	"strings"
	"unicode"
)

// CaseMode controls case sensitivity.
type CaseMode uint8

const (
	CaseSmart CaseMode = iota
	CaseIgnore
	CaseRespect
)

// TermType describes how an individual query term matches.
type TermType uint8

const (
	TermFuzzy TermType = iota
	TermExact
	TermPrefix
	TermSuffix
	TermEqual
)

// Term is a single search term inside an OR-group.
type Term struct {
	Type          TermType
	Inv           bool
	CaseSensitive bool
	NonASCII      bool
	Bytes         []byte
	Runes         []rune
}

// TermSet is a disjunction (OR) of terms; at least one term in the set must match.
type TermSet []Term

// Pattern is a conjunction (AND) of TermSets parsed from a user query string.
type Pattern struct {
	Raw      string
	TermSets []TermSet
	Scheme   Scheme
	CaseMode CaseMode
	Exact    bool
	PureAND  bool // true if no OR groups and no inverted terms (safe for incremental narrowing)
}

// ParsePattern parses an fzf-compatible extended search query string.
//
// Supported syntax:
//   - foo bar     : matches foo AND bar
//   - foo | bar   : matches foo OR bar
//   - 'foo        : exact substring match (or fuzzy if --exact is set)
//   - ^foo        : prefix match
//   - foo$        : suffix match
//   - ^foo$       : exact whole-line match
//   - !foo        : inverse match (must NOT match foo)
//   - !'foo !^foo : inverse exact/prefix/suffix
func ParsePattern(query string, caseMode CaseMode, exactDefault bool, scheme Scheme) *Pattern {
	p := &Pattern{
		Raw:      query,
		Scheme:   scheme,
		CaseMode: caseMode,
		Exact:    exactDefault,
		PureAND:  true,
	}

	tokens := splitQueryTokens(query)
	if len(tokens) == 0 {
		return p
	}

	var curSet TermSet
	expectOr := false

	for _, tok := range tokens {
		if tok == "|" {
			if len(curSet) > 0 {
				expectOr = true
				p.PureAND = false
			}
			continue
		}

		term, ok := parseTerm(tok, caseMode, exactDefault)
		if !ok {
			continue
		}
		if term.Inv {
			p.PureAND = false
		}

		if expectOr {
			curSet = append(curSet, term)
			expectOr = false
		} else {
			if len(curSet) > 0 {
				p.TermSets = append(p.TermSets, curSet)
			}
			curSet = TermSet{term}
		}
	}
	if len(curSet) > 0 {
		p.TermSets = append(p.TermSets, curSet)
	}

	return p
}

// splitQueryTokens splits query by spaces, allowing "\ " to escape literal spaces.
func splitQueryTokens(query string) []string {
	var tokens []string
	var buf strings.Builder
	escaped := false

	for i := 0; i < len(query); i++ {
		c := query[i]
		if escaped {
			buf.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && i+1 < len(query) && query[i+1] == ' ' {
			escaped = true
			continue
		}
		if c == ' ' || c == '\t' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			continue
		}
		buf.WriteByte(c)
	}
	if buf.Len() > 0 {
		tokens = append(tokens, buf.String())
	}
	return tokens
}

func parseTerm(tok string, caseMode CaseMode, exactDefault bool) (Term, bool) {
	inv := false
	if strings.HasPrefix(tok, "!") {
		inv = true
		tok = tok[1:]
	}
	if tok == "" {
		return Term{}, false
	}

	ttype := TermFuzzy
	if exactDefault {
		ttype = TermExact
	}

	switch {
	case strings.HasPrefix(tok, "'"):
		tok = tok[1:]
		if exactDefault {
			ttype = TermFuzzy
		} else {
			ttype = TermExact
		}
	case strings.HasPrefix(tok, "^") && strings.HasSuffix(tok, "$") && len(tok) > 2:
		tok = tok[1 : len(tok)-1]
		ttype = TermEqual
	case strings.HasPrefix(tok, "^"):
		tok = tok[1:]
		ttype = TermPrefix
	case strings.HasSuffix(tok, "$"):
		tok = tok[:len(tok)-1]
		ttype = TermSuffix
	}

	if tok == "" {
		return Term{}, false
	}

	// Determine case sensitivity
	caseSensitive := false
	switch caseMode {
	case CaseRespect:
		caseSensitive = true
	case CaseIgnore:
		caseSensitive = false
	case CaseSmart:
		for _, r := range tok {
			if unicode.IsUpper(r) {
				caseSensitive = true
				break
			}
		}
	}

	// Check if ASCII and pre-lowercase when case-insensitive
	nonASCII := false
	for i := 0; i < len(tok); i++ {
		if tok[i] >= 0x80 {
			nonASCII = true
			break
		}
	}

	var b []byte
	var rs []rune
	if !caseSensitive {
		lower := strings.ToLower(tok)
		b = []byte(lower)
		if nonASCII {
			rs = []rune(lower)
		}
	} else {
		b = []byte(tok)
		if nonASCII {
			rs = []rune(tok)
		}
	}

	return Term{
		Type:          ttype,
		Inv:           inv,
		CaseSensitive: caseSensitive,
		NonASCII:      nonASCII,
		Bytes:         b,
		Runes:         rs,
	}, true
}

// IsEmpty reports whether the pattern has no active search terms.
func (p *Pattern) IsEmpty() bool {
	return p == nil || len(p.TermSets) == 0
}

// CanNarrowFrom reports whether a result set matching prev is guaranteed to be a superset
// of results matching p (so we can filter prev's matches instead of rescanning the entire store).
func (p *Pattern) CanNarrowFrom(prev *Pattern) bool {
	if prev == nil || prev.IsEmpty() || p.IsEmpty() {
		return false
	}
	if !p.PureAND || !prev.PureAND {
		return false
	}
	if p.CaseMode != prev.CaseMode || p.Exact != prev.Exact || p.Scheme != prev.Scheme {
		return false
	}
	// If the new raw query simply extends the old raw query without trailing space shenanigans,
	// verify every previous term is still a prefix/subsequence of the corresponding new term
	// with compatible case sensitivity.
	if len(p.TermSets) < len(prev.TermSets) {
		return false
	}
	for i, prevSet := range prev.TermSets {
		if len(prevSet) != 1 || len(p.TermSets[i]) != 1 {
			return false
		}
		pt := prevSet[0]
		nt := p.TermSets[i][0]
		if pt.Type != nt.Type || pt.Inv || nt.Inv {
			return false
		}
		if pt.CaseSensitive && !nt.CaseSensitive {
			return false
		}
		if pt.Type == TermSuffix || pt.Type == TermEqual {
			if string(pt.Bytes) != string(nt.Bytes) {
				return false
			}
			continue
		}
		// For fuzzy, exact, prefix: if old term bytes are a prefix of lowercased new term bytes
		// (or exact match when case-sensitive), every match of nt must also match pt.
		newLower := strings.ToLower(string(nt.Bytes))
		oldLower := strings.ToLower(string(pt.Bytes))
		if !strings.HasPrefix(newLower, oldLower) {
			return false
		}
	}
	return true
}

// Match evaluates the pattern against text.
// If withPos is true, matched byte indices are returned (deduplicated/sorted is optional for callers).
func (p *Pattern) Match(
	text []byte,
	textNonASCII bool,
	baseOff int,
	withPos bool,
	slab *Slab,
	posOut []int,
) (int, bool, []int) {
	if len(p.TermSets) == 0 {
		return 0, true, posOut
	}

	totalScore := 0
	for i := range p.TermSets {
		set := p.TermSets[i]
		setMatched := false
		bestSetScore := -1

		for j := range set {
			term := &set[j]
			sc, ok, newPos := matchTerm(term, text, textNonASCII, p.Scheme, baseOff, withPos && !term.Inv, slab, posOut)
			if term.Inv {
				ok = !ok
				sc = 0
			} else if ok {
				posOut = newPos
			}
			if ok {
				setMatched = true
				if sc > bestSetScore {
					bestSetScore = sc
				}
				// Short-circuit OR group if we don't need best score among alternatives,
				// or break on first match when inverted.
				if term.Inv || len(set) == 1 {
					break
				}
			}
		}
		if !setMatched {
			return 0, false, posOut
		}
		totalScore += bestSetScore
	}

	return totalScore, true, posOut
}

func matchTerm(
	term *Term,
	text []byte,
	textNonASCII bool,
	scheme Scheme,
	baseOff int,
	withPos bool,
	slab *Slab,
	posOut []int,
) (int, bool, []int) {
	switch term.Type {
	case TermFuzzy:
		if !textNonASCII && !term.NonASCII {
			return FuzzyMatchASCII(text, term.Bytes, term.CaseSensitive, scheme, baseOff, withPos, slab, posOut)
		}
		patRunes := term.Runes
		if patRunes == nil {
			patRunes = []rune(string(term.Bytes))
		}
		return FuzzyMatchUnicode(text, patRunes, term.CaseSensitive, scheme, baseOff, withPos, slab, posOut)
	case TermExact:
		return ExactMatch(text, term.Bytes, term.CaseSensitive, scheme, baseOff, withPos, posOut)
	case TermPrefix:
		return PrefixMatch(text, term.Bytes, term.CaseSensitive, scheme, baseOff, withPos, posOut)
	case TermSuffix:
		return SuffixMatch(text, term.Bytes, term.CaseSensitive, scheme, baseOff, withPos, posOut)
	case TermEqual:
		return EqualMatch(text, term.Bytes, term.CaseSensitive, withPos, posOut)
	default:
		return 0, false, posOut
	}
}
