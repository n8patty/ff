package matcher

import (
	"bytes"
	"unicode"
	"unicode/utf8"
)

// Scoring constants modeled on fzf FuzzyMatchV2 with path/basename awareness.
const (
	scoreMatch        = 16
	scoreGapStart     = -3
	scoreGapExtension = -1

	bonusBoundary          = scoreMatch / 2     // 8
	bonusNonWord           = scoreMatch / 2     // 8
	bonusCamel123          = bonusBoundary - 1  // 7
	bonusConsecutive       = 4
	bonusBoundaryWhite     = bonusBoundary + 2  // 10
	bonusBoundaryDelimiter = bonusBoundary + 1  // 9
	bonusFirstCharMult     = 2
	bonusBasenameMatch     = 6 // extra bonus per match inside basename in path scheme
	bonusBasenameStart     = 12 // extra bonus for matching start of basename
)

// Scheme controls scoring bonuses.
type Scheme uint8

const (
	SchemeDefault Scheme = iota
	SchemePath
)

// Character classes for O(1) boundary bonus lookup.
const (
	charWhite uint8 = iota
	charNonWord
	charDelimiter
	charPathSep
	charLower
	charUpper
	charNumber
	numCharClasses
)

var (
	asciiLower   [256]byte
	asciiClass   [256]uint8
	bonusDefault [numCharClasses][numCharClasses]int16
	bonusPath    [numCharClasses][numCharClasses]int16
)

func init() {
	for i := 0; i < 256; i++ {
		b := byte(i)
		if b >= 'A' && b <= 'Z' {
			asciiLower[i] = b + ('a' - 'A')
			asciiClass[i] = charUpper
		} else {
			asciiLower[i] = b
			switch {
			case b >= 'a' && b <= 'z':
				asciiClass[i] = charLower
			case b >= '0' && b <= '9':
				asciiClass[i] = charNumber
			case b == ' ' || b == '\t' || b == '\n' || b == '\r':
				asciiClass[i] = charWhite
			case b == '/' || b == '\\':
				asciiClass[i] = charPathSep
			case b == '-' || b == '_' || b == '.' || b == ':' || b == ';' || b == ',' || b == '|':
				asciiClass[i] = charDelimiter
			default:
				asciiClass[i] = charNonWord
			}
		}
	}

	initBonusMatrix(&bonusDefault, false)
	initBonusMatrix(&bonusPath, true)
}

func initBonusMatrix(m *[numCharClasses][numCharClasses]int16, pathMode bool) {
	for prev := uint8(0); prev < numCharClasses; prev++ {
		for curr := uint8(0); curr < numCharClasses; curr++ {
			var b int16
			if curr > charPathSep { // alphanumeric
				switch prev {
				case charWhite:
					b = bonusBoundaryWhite
				case charPathSep:
					if pathMode {
						b = bonusBoundaryWhite + 2
					} else {
						b = bonusBoundaryDelimiter
					}
				case charDelimiter:
					b = bonusBoundaryDelimiter
				case charNonWord:
					b = bonusBoundary
				case charLower:
					if curr == charUpper || curr == charNumber {
						b = bonusCamel123
					}
				case charUpper:
					if curr == charNumber {
						b = bonusCamel123
					}
				case charNumber:
					if curr == charLower || curr == charUpper {
						b = bonusCamel123
					}
				}
			} else if curr == charNonWord || curr == charDelimiter || curr == charPathSep {
				b = bonusNonWord / 2
			}
			m[prev][curr] = b
		}
	}
}

func runeClass(r rune) uint8 {
	if r < 128 {
		return asciiClass[byte(r)]
	}
	switch {
	case unicode.IsLower(r):
		return charLower
	case unicode.IsUpper(r):
		return charUpper
	case unicode.IsDigit(r):
		return charNumber
	case unicode.IsSpace(r):
		return charWhite
	default:
		return charNonWord
	}
}

// Slab holds reusable scratch buffers owned by a single worker goroutine
// to avoid per-item heap allocations during matching.
type Slab struct {
	h0    []int16
	c0    []int16
	b     []int16
	f     []int32 // first occurrence index for each pattern char
	hMat  []int16
	cMat  []int16
	runes []rune
	rOff  []int // byte offset for each rune in runes
}

// NewSlab allocates a Slab with sensible initial capacities.
func NewSlab() *Slab {
	return &Slab{
		h0:    make([]int16, 0, 512),
		c0:    make([]int16, 0, 512),
		b:     make([]int16, 0, 512),
		f:     make([]int32, 0, 64),
		hMat:  make([]int16, 0, 4096),
		cMat:  make([]int16, 0, 4096),
		runes: make([]rune, 0, 256),
		rOff:  make([]int, 0, 256),
	}
}

func ensureInt16(s []int16, n int) []int16 {
	if cap(s) < n {
		return make([]int16, n)
	}
	return s[:n]
}

func ensureInt32(s []int32, n int) []int32 {
	if cap(s) < n {
		return make([]int32, n)
	}
	return s[:n]
}

// FuzzyMatchASCII performs high-speed Smith-Waterman fuzzy matching on pure ASCII bytes.
// pattern must already be lowercased if !caseSensitive.
// If withPos is true, matched byte indices are appended to posOut.
func FuzzyMatchASCII(
	text []byte,
	pattern []byte,
	caseSensitive bool,
	scheme Scheme,
	baseOff int,
	withPos bool,
	slab *Slab,
	posOut []int,
) (int, bool, []int) {
	M := len(pattern)
	if M == 0 {
		return 0, true, posOut
	}
	N := len(text)
	if M > N {
		return 0, false, posOut
	}

	// Phase 1: SIMD-accelerated subsequence prefilter using bytes.IndexByte.
	// Use a stack buffer for typical pattern lengths (<= 64) to keep hot data in registers/L1.
	var fStack [64]int32
	var F []int32
	if M <= len(fStack) {
		F = fStack[:M]
	} else {
		slab.f = ensureInt32(slab.f, M)
		F = slab.f
	}

	pos := 0
	if caseSensitive {
		for pi := 0; pi < M; pi++ {
			idx := bytes.IndexByte(text[pos:], pattern[pi])
			if idx < 0 {
				return 0, false, posOut
			}
			pos += idx
			F[pi] = int32(pos)
			pos++
		}
	} else {
		for pi := 0; pi < M; pi++ {
			pchar := pattern[pi]
			rem := text[pos:]
			idx := bytes.IndexByte(rem, pchar)
			if pchar >= 'a' && pchar <= 'z' {
				upper := pchar - 32
				if idx < 0 {
					idx = bytes.IndexByte(rem, upper)
				} else if idx > 0 {
					if idxU := bytes.IndexByte(rem[:idx], upper); idxU >= 0 {
						idx = idxU
					}
				}
			}
			if idx < 0 {
				return 0, false, posOut
			}
			pos += idx
			F[pi] = int32(pos)
			pos++
		}
	}
	lastMatchIdx := int(F[M-1])
	startIdx := int(F[0])

	// Find the last occurrence of pattern[M-1] to tighten the DP window.
	endIdx := lastMatchIdx
	lastPat := pattern[M-1]
	if lastMatchIdx+1 < N {
		tail := text[lastMatchIdx+1:]
		if caseSensitive {
			if idx := bytes.LastIndexByte(tail, lastPat); idx >= 0 {
				endIdx = lastMatchIdx + 1 + idx
			}
		} else {
			idx := bytes.LastIndexByte(tail, lastPat)
			if lastPat >= 'a' && lastPat <= 'z' {
				upper := lastPat - 32
				if idx < 0 {
					idx = bytes.LastIndexByte(tail, upper)
				} else if idx+1 < len(tail) {
					if idxU := bytes.LastIndexByte(tail[idx+1:], upper); idxU >= 0 {
						idx = idx + 1 + idxU
					}
				}
			}
			if idx >= 0 {
				endIdx = lastMatchIdx + 1 + idx
			}
		}
	}

	bonusTbl := &bonusDefault
	if scheme == SchemePath {
		bonusTbl = &bonusPath
	}

	// Fast path for single-character patterns: no DP matrix needed.
	if M == 1 {
		pchar := pattern[0]
		bestScore := -1
		bestPos := startIdx
		var prevClass uint8 = charWhite
		if startIdx > 0 {
			prevClass = asciiClass[text[startIdx-1]]
		}
		for j := startIdx; j <= endIdx; j++ {
			ch := text[j]
			currClass := asciiClass[ch]
			matched := false
			if caseSensitive {
				matched = ch == pchar
			} else {
				matched = asciiLower[ch] == pchar
			}
			if matched {
				b := int(bonusTbl[prevClass][currClass])
				if j == 0 {
					b = bonusBoundaryWhite
				}
				sc := scoreMatch + b*bonusFirstCharMult
				if scheme == SchemePath {
					if j >= baseOff {
						sc += bonusBasenameMatch
						if j == baseOff {
							sc += bonusBasenameStart
						}
					}
				}
				if sc > bestScore {
					bestScore = sc
					bestPos = j
				}
			}
			prevClass = currClass
		}
		if withPos {
			posOut = append(posOut, bestPos)
		}
		return bestScore, true, posOut
	}

	// Phase 2: Smith-Waterman DP over window [startIdx .. endIdx].
	W := endIdx - startIdx + 1
	// Guard against pathological ultra-long lines (e.g. minified JS blobs):
	// cap DP window to 1024 bytes when scoring, falling back to greedy alignment.
	const maxDPWidth = 1024
	if W > maxDPWidth && M*W > 65536 {
		return greedyScoreASCII(text, pattern, F, scheme, baseOff, withPos, posOut)
	}

	slab.b = ensureInt16(slab.b, W)
	B := slab.b

	var prevClass uint8 = charWhite
	if startIdx > 0 {
		prevClass = asciiClass[text[startIdx-1]]
	}
	for k := 0; k < W; k++ {
		j := startIdx + k
		currClass := asciiClass[text[j]]
		var bn int16
		if j == 0 {
			bn = bonusBoundaryWhite
		} else {
			bn = bonusTbl[prevClass][currClass]
		}
		if scheme == SchemePath && j >= baseOff {
			bn += bonusBasenameMatch
			if j == baseOff {
				bn += bonusBasenameStart
			}
		}
		B[k] = bn
		prevClass = currClass
	}

	if !withPos {
		// 1D row-by-row Smith-Waterman (L1-cache friendly, zero traceback matrix).
		slab.h0 = ensureInt16(slab.h0, W)
		slab.c0 = ensureInt16(slab.c0, W)
		H0 := slab.h0
		C0 := slab.c0

		// Row 0 (pattern[0])
		p0 := pattern[0]
		var maxS int16
		for k := 0; k < W; k++ {
			ch := text[startIdx+k]
			var eq bool
			if caseSensitive {
				eq = ch == p0
			} else {
				eq = asciiLower[ch] == p0
			}
			var s int16
			if eq {
				s = scoreMatch + B[k]*bonusFirstCharMult
				C0[k] = 1
			} else {
				C0[k] = 0
			}
			// Gap from left
			if k > 0 {
				gap := H0[k-1] + scoreGapExtension
				if C0[k-1] > 0 {
					gap = H0[k-1] + scoreGapStart
				}
				if gap > s {
					s = gap
					C0[k] = 0
				}
			}
			if s < 0 {
				s = 0
			}
			H0[k] = s
			if s > maxS {
				maxS = s
			}
		}

		// Rows 1 .. M-1
		for i := 1; i < M; i++ {
			piChar := pattern[i]
			fIdx := int(F[i]) - startIdx
			// Previous row values at k = fIdx - 1
			var prevH int16
			var prevC int16
			if fIdx > 0 {
				prevH = H0[fIdx-1]
				prevC = C0[fIdx-1]
			}
			// Zero out unreachable prefix before fIdx
			for k := 0; k < fIdx; k++ {
				H0[k] = 0
				C0[k] = 0
			}
			var leftH int16
			var leftC int16
			for k := fIdx; k < W; k++ {
				origH := H0[k]
				origC := C0[k]

				var s1 int16
				var c1 int16
				ch := text[startIdx+k]
				var eq bool
				if caseSensitive {
					eq = ch == piChar
				} else {
					eq = asciiLower[ch] == piChar
				}
				if eq && prevH > 0 {
					s1 = prevH + scoreMatch
					b := B[k]
					c1 = prevC + 1
					if prevC > 0 {
						// Consecutive match: preserve boundary bonus from run start or consecutive bonus
						consec := int16(bonusConsecutive)
						if b > consec {
							consec = b
						}
						// Carry forward boundary bonus if we started at a strong boundary
						if prevC == 1 && k > 0 && B[k-1] > consec {
							consec = B[k-1]
						}
						b = consec
					}
					s1 += b
				}

				var s2 int16
				if leftH > 0 {
					if leftC > 0 {
						s2 = leftH + scoreGapStart
					} else {
						s2 = leftH + scoreGapExtension
					}
				}

				if s1 >= s2 && s1 > 0 {
					H0[k] = s1
					C0[k] = c1
					leftH = s1
					leftC = c1
				} else if s2 > 0 {
					H0[k] = s2
					C0[k] = 0
					leftH = s2
					leftC = 0
				} else {
					H0[k] = 0
					C0[k] = 0
					leftH = 0
					leftC = 0
				}

				prevH = origH
				prevC = origC
			}
		}

		// Best score on final row
		var best int16
		fLast := int(F[M-1]) - startIdx
		for k := fLast; k < W; k++ {
			if H0[k] > best {
				best = H0[k]
			}
		}
		return int(best), true, posOut
	}

	// Traceback mode (withPos == true): compute full M x W matrix.
	totalCells := M * W
	slab.hMat = ensureInt16(slab.hMat, totalCells)
	slab.cMat = ensureInt16(slab.cMat, totalCells)
	H := slab.hMat
	C := slab.cMat

	// Row 0
	p0 := pattern[0]
	for k := 0; k < W; k++ {
		ch := text[startIdx+k]
		var eq bool
		if caseSensitive {
			eq = ch == p0
		} else {
			eq = asciiLower[ch] == p0
		}
		var s int16
		var c int16
		if eq {
			s = scoreMatch + B[k]*bonusFirstCharMult
			c = 1
		}
		if k > 0 {
			gap := H[k-1] + scoreGapExtension
			if C[k-1] > 0 {
				gap = H[k-1] + scoreGapStart
			}
			if gap > s {
				s = gap
				c = 0
			}
		}
		if s < 0 {
			s = 0
		}
		H[k] = s
		C[k] = c
	}

	// Rows 1 .. M-1
	for i := 1; i < M; i++ {
		piChar := pattern[i]
		fIdx := int(F[i]) - startIdx
		rowOff := i * W
		prevRowOff := (i - 1) * W

		for k := 0; k < fIdx; k++ {
			H[rowOff+k] = 0
			C[rowOff+k] = 0
		}

		var leftH int16
		var leftC int16
		for k := fIdx; k < W; k++ {
			var s1 int16
			var c1 int16
			ch := text[startIdx+k]
			var eq bool
			if caseSensitive {
				eq = ch == piChar
			} else {
				eq = asciiLower[ch] == piChar
			}
			if eq && k > 0 && H[prevRowOff+k-1] > 0 {
				prevH := H[prevRowOff+k-1]
				prevC := C[prevRowOff+k-1]
				s1 = prevH + scoreMatch
				b := B[k]
				c1 = prevC + 1
				if prevC > 0 {
					consec := int16(bonusConsecutive)
					if b > consec {
						consec = b
					}
					if prevC == 1 && B[k-1] > consec {
						consec = B[k-1]
					}
					b = consec
				}
				s1 += b
			}

			var s2 int16
			if leftH > 0 {
				if leftC > 0 {
					s2 = leftH + scoreGapStart
				} else {
					s2 = leftH + scoreGapExtension
				}
			}

			if s1 >= s2 && s1 > 0 {
				H[rowOff+k] = s1
				C[rowOff+k] = c1
				leftH = s1
				leftC = c1
			} else if s2 > 0 {
				H[rowOff+k] = s2
				C[rowOff+k] = 0
				leftH = s2
				leftC = 0
			} else {
				H[rowOff+k] = 0
				C[rowOff+k] = 0
				leftH = 0
				leftC = 0
			}
		}
	}

	// Locate best ending cell on row M-1
	lastRowOff := (M - 1) * W
	best := int16(-1)
	bestK := int(F[M-1]) - startIdx
	for k := bestK; k < W; k++ {
		if H[lastRowOff+k] > best {
			best = H[lastRowOff+k]
			bestK = k
		}
	}

	// Backtrack from (M-1, bestK): C[idx] > 0 iff cell came from a match (diagonal),
	// C[idx] == 0 iff cell came from a left gap.
	startPosLen := len(posOut)
	i := M - 1
	k := bestK
	for i >= 0 && k >= 0 {
		if C[i*W+k] > 0 {
			posOut = append(posOut, startIdx+k)
			i--
			k--
		} else {
			k--
		}
	}

	// Reverse appended positions to ascending order
	endPosLen := len(posOut)
	for l, r := startPosLen, endPosLen-1; l < r; l, r = l+1, r-1 {
		posOut[l], posOut[r] = posOut[r], posOut[l]
	}

	return int(best), true, posOut
}

func greedyScoreASCII(
	text, pattern []byte,
	F []int32,
	scheme Scheme,
	baseOff int,
	withPos bool,
	posOut []int,
) (int, bool, []int) {
	M := len(pattern)
	score := 0
	prev := -2
	for i := 0; i < M; i++ {
		pos := int(F[i])
		score += scoreMatch
		if pos == prev+1 {
			score += bonusConsecutive
		} else if prev >= 0 {
			score += scoreGapStart + (pos-prev-1)*scoreGapExtension
		}
		if scheme == SchemePath && pos >= baseOff {
			score += bonusBasenameMatch
		}
		if withPos {
			posOut = append(posOut, pos)
		}
		prev = pos
	}
	if score < 1 {
		score = 1
	}
	return score, true, posOut
}

// FuzzyMatchUnicode performs Smith-Waterman fuzzy matching on arbitrary UTF-8 text.
// patternRunes must already be lowercased if !caseSensitive.
// Returned positions in posOut are byte offsets in text (for consistent highlighting).
func FuzzyMatchUnicode(
	text []byte,
	patternRunes []rune,
	caseSensitive bool,
	scheme Scheme,
	baseOff int,
	withPos bool,
	slab *Slab,
	posOut []int,
) (int, bool, []int) {
	M := len(patternRunes)
	if M == 0 {
		return 0, true, posOut
	}

	// Decode text into slab.runes and slab.rOff
	slab.runes = slab.runes[:0]
	slab.rOff = slab.rOff[:0]
	for off := 0; off < len(text); {
		r, sz := utf8.DecodeRune(text[off:])
		slab.runes = append(slab.runes, r)
		slab.rOff = append(slab.rOff, off)
		off += sz
	}
	runes := slab.runes
	rOff := slab.rOff
	N := len(runes)
	if M > N {
		return 0, false, posOut
	}

	// Forward prefilter
	slab.f = ensureInt32(slab.f, M)
	F := slab.f
	pi := 0
	pchar := patternRunes[0]
	lastMatchIdx := -1
	for j := 0; j < N; j++ {
		r := runes[j]
		if !caseSensitive {
			r = unicode.ToLower(r)
		}
		if r == pchar {
			F[pi] = int32(j)
			pi++
			if pi == M {
				lastMatchIdx = j
				break
			}
			pchar = patternRunes[pi]
		}
	}
	if pi < M {
		return 0, false, posOut
	}

	startIdx := int(F[0])
	endIdx := lastMatchIdx
	lastPat := patternRunes[M-1]
	for j := N - 1; j > lastMatchIdx; j-- {
		r := runes[j]
		if !caseSensitive {
			r = unicode.ToLower(r)
		}
		if r == lastPat {
			endIdx = j
			break
		}
	}

	bonusTbl := &bonusDefault
	if scheme == SchemePath {
		bonusTbl = &bonusPath
	}

	W := endIdx - startIdx + 1
	slab.b = ensureInt16(slab.b, W)
	B := slab.b
	var prevClass uint8 = charWhite
	if startIdx > 0 {
		prevClass = runeClass(runes[startIdx-1])
	}
	for k := 0; k < W; k++ {
		j := startIdx + k
		currClass := runeClass(runes[j])
		var bn int16
		if j == 0 {
			bn = bonusBoundaryWhite
		} else {
			bn = bonusTbl[prevClass][currClass]
		}
		if scheme == SchemePath && rOff[j] >= baseOff {
			bn += bonusBasenameMatch
			if rOff[j] == baseOff {
				bn += bonusBasenameStart
			}
		}
		B[k] = bn
		prevClass = currClass
	}

	if M == 1 {
		best := -1
		bestPos := startIdx
		for k := 0; k < W; k++ {
			r := runes[startIdx+k]
			if !caseSensitive {
				r = unicode.ToLower(r)
			}
			if r == patternRunes[0] {
				sc := scoreMatch + int(B[k])*bonusFirstCharMult
				if sc > best {
					best = sc
					bestPos = startIdx + k
				}
			}
		}
		if withPos {
			posOut = append(posOut, rOff[bestPos])
		}
		return best, true, posOut
	}

	if !withPos {
		slab.h0 = ensureInt16(slab.h0, W)
		slab.c0 = ensureInt16(slab.c0, W)
		H0 := slab.h0
		C0 := slab.c0

		p0 := patternRunes[0]
		for k := 0; k < W; k++ {
			r := runes[startIdx+k]
			if !caseSensitive {
				r = unicode.ToLower(r)
			}
			var s int16
			if r == p0 {
				s = scoreMatch + B[k]*bonusFirstCharMult
				C0[k] = 1
			} else {
				C0[k] = 0
			}
			if k > 0 {
				gap := H0[k-1] + scoreGapExtension
				if C0[k-1] > 0 {
					gap = H0[k-1] + scoreGapStart
				}
				if gap > s {
					s = gap
					C0[k] = 0
				}
			}
			if s < 0 {
				s = 0
			}
			H0[k] = s
		}

		for i := 1; i < M; i++ {
			piChar := patternRunes[i]
			fIdx := int(F[i]) - startIdx
			var prevH, prevC int16
			if fIdx > 0 {
				prevH = H0[fIdx-1]
				prevC = C0[fIdx-1]
			}
			for k := 0; k < fIdx; k++ {
				H0[k] = 0
				C0[k] = 0
			}
			var leftH, leftC int16
			for k := fIdx; k < W; k++ {
				origH := H0[k]
				origC := C0[k]
				r := runes[startIdx+k]
				if !caseSensitive {
					r = unicode.ToLower(r)
				}
				var s1, c1 int16
				if r == piChar && prevH > 0 {
					s1 = prevH + scoreMatch
					b := B[k]
					c1 = prevC + 1
					if prevC > 0 {
						consec := int16(bonusConsecutive)
						if b > consec {
							consec = b
						}
						if prevC == 1 && k > 0 && B[k-1] > consec {
							consec = B[k-1]
						}
						b = consec
					}
					s1 += b
				}
				var s2 int16
				if leftH > 0 {
					if leftC > 0 {
						s2 = leftH + scoreGapStart
					} else {
						s2 = leftH + scoreGapExtension
					}
				}
				if s1 >= s2 && s1 > 0 {
					H0[k] = s1
					C0[k] = c1
					leftH = s1
					leftC = c1
				} else if s2 > 0 {
					H0[k] = s2
					C0[k] = 0
					leftH = s2
					leftC = 0
				} else {
					H0[k] = 0
					C0[k] = 0
					leftH = 0
					leftC = 0
				}
				prevH = origH
				prevC = origC
			}
		}

		var best int16
		fLast := int(F[M-1]) - startIdx
		for k := fLast; k < W; k++ {
			if H0[k] > best {
				best = H0[k]
			}
		}
		return int(best), true, posOut
	}

	// Traceback mode for Unicode
	totalCells := M * W
	slab.hMat = ensureInt16(slab.hMat, totalCells)
	slab.cMat = ensureInt16(slab.cMat, totalCells)
	H := slab.hMat
	C := slab.cMat

	p0 := patternRunes[0]
	for k := 0; k < W; k++ {
		r := runes[startIdx+k]
		if !caseSensitive {
			r = unicode.ToLower(r)
		}
		var s, c int16
		if r == p0 {
			s = scoreMatch + B[k]*bonusFirstCharMult
			c = 1
		}
		if k > 0 {
			gap := H[k-1] + scoreGapExtension
			if C[k-1] > 0 {
				gap = H[k-1] + scoreGapStart
			}
			if gap > s {
				s = gap
				c = 0
			}
		}
		if s < 0 {
			s = 0
		}
		H[k] = s
		C[k] = c
	}

	for i := 1; i < M; i++ {
		piChar := patternRunes[i]
		fIdx := int(F[i]) - startIdx
		rowOff := i * W
		prevRowOff := (i - 1) * W
		for k := 0; k < fIdx; k++ {
			H[rowOff+k] = 0
			C[rowOff+k] = 0
		}
		var leftH, leftC int16
		for k := fIdx; k < W; k++ {
			r := runes[startIdx+k]
			if !caseSensitive {
				r = unicode.ToLower(r)
			}
			var s1, c1 int16
			if r == piChar && k > 0 && H[prevRowOff+k-1] > 0 {
				prevH := H[prevRowOff+k-1]
				prevC := C[prevRowOff+k-1]
				s1 = prevH + scoreMatch
				b := B[k]
				c1 = prevC + 1
				if prevC > 0 {
					consec := int16(bonusConsecutive)
					if b > consec {
						consec = b
					}
					if prevC == 1 && B[k-1] > consec {
						consec = B[k-1]
					}
					b = consec
				}
				s1 += b
			}
			var s2 int16
			if leftH > 0 {
				if leftC > 0 {
					s2 = leftH + scoreGapStart
				} else {
					s2 = leftH + scoreGapExtension
				}
			}
			if s1 >= s2 && s1 > 0 {
				H[rowOff+k] = s1
				C[rowOff+k] = c1
				leftH = s1
				leftC = c1
			} else if s2 > 0 {
				H[rowOff+k] = s2
				C[rowOff+k] = 0
				leftH = s2
				leftC = 0
			} else {
				H[rowOff+k] = 0
				C[rowOff+k] = 0
				leftH = 0
				leftC = 0
			}
		}
	}

	lastRowOff := (M - 1) * W
	best := int16(-1)
	bestK := int(F[M-1]) - startIdx
	for k := bestK; k < W; k++ {
		if H[lastRowOff+k] > best {
			best = H[lastRowOff+k]
			bestK = k
		}
	}

	startPosLen := len(posOut)
	i := M - 1
	k := bestK
	for i >= 0 && k >= 0 {
		if C[i*W+k] > 0 {
			posOut = append(posOut, rOff[startIdx+k])
			i--
			k--
		} else {
			k--
		}
	}
	endPosLen := len(posOut)
	for l, r := startPosLen, endPosLen-1; l < r; l, r = l+1, r-1 {
		posOut[l], posOut[r] = posOut[r], posOut[l]
	}
	return int(best), true, posOut
}

// ExactMatch performs fast exact substring matching with boundary scoring.
func ExactMatch(
	text []byte,
	pattern []byte,
	caseSensitive bool,
	scheme Scheme,
	baseOff int,
	withPos bool,
	posOut []int,
) (int, bool, []int) {
	M := len(pattern)
	if M == 0 {
		return 0, true, posOut
	}
	N := len(text)
	if M > N {
		return 0, false, posOut
	}

	bonusTbl := &bonusDefault
	if scheme == SchemePath {
		bonusTbl = &bonusPath
	}

	bestScore := -1
	bestStart := -1
	p0 := pattern[0]

	limit := N - M
	for j := 0; j <= limit; j++ {
		ch := text[j]
		if caseSensitive {
			if ch != p0 {
				continue
			}
		} else {
			if asciiLower[ch] != p0 {
				continue
			}
		}
		matched := true
		if caseSensitive {
			for k := 1; k < M; k++ {
				if text[j+k] != pattern[k] {
					matched = false
					break
				}
			}
		} else {
			for k := 1; k < M; k++ {
				if asciiLower[text[j+k]] != pattern[k] {
					matched = false
					break
				}
			}
		}
		if matched {
			var bn int
			if j == 0 {
				bn = bonusBoundaryWhite
			} else {
				bn = int(bonusTbl[asciiClass[text[j-1]]][asciiClass[text[j]]])
			}
			sc := M*scoreMatch + bn*bonusFirstCharMult + (M-1)*bonusConsecutive
			if scheme == SchemePath && j >= baseOff {
				sc += M * bonusBasenameMatch
				if j == baseOff {
					sc += bonusBasenameStart
				}
			}
			if sc > bestScore {
				bestScore = sc
				bestStart = j
			}
		}
	}

	if bestStart < 0 {
		return 0, false, posOut
	}
	if withPos {
		for k := 0; k < M; k++ {
			posOut = append(posOut, bestStart+k)
		}
	}
	return bestScore, true, posOut
}

// PrefixMatch matches pattern strictly at the start of text (skipping leading whitespace).
func PrefixMatch(
	text []byte,
	pattern []byte,
	caseSensitive bool,
	scheme Scheme,
	baseOff int,
	withPos bool,
	posOut []int,
) (int, bool, []int) {
	M := len(pattern)
	if M == 0 {
		return 0, true, posOut
	}
	start := 0
	for start < len(text) && (text[start] == ' ' || text[start] == '\t') {
		start++
	}
	if start+M > len(text) {
		return 0, false, posOut
	}
	if caseSensitive {
		for k := 0; k < M; k++ {
			if text[start+k] != pattern[k] {
				return 0, false, posOut
			}
		}
	} else {
		for k := 0; k < M; k++ {
			if asciiLower[text[start+k]] != pattern[k] {
				return 0, false, posOut
			}
		}
	}
	sc := M*scoreMatch + bonusBoundaryWhite*bonusFirstCharMult + (M-1)*bonusConsecutive
	if scheme == SchemePath && start >= baseOff {
		sc += M*bonusBasenameMatch + bonusBasenameStart
	}
	if withPos {
		for k := 0; k < M; k++ {
			posOut = append(posOut, start+k)
		}
	}
	return sc, true, posOut
}

// SuffixMatch matches pattern strictly at the end of text (ignoring trailing whitespace).
func SuffixMatch(
	text []byte,
	pattern []byte,
	caseSensitive bool,
	scheme Scheme,
	baseOff int,
	withPos bool,
	posOut []int,
) (int, bool, []int) {
	M := len(pattern)
	if M == 0 {
		return 0, true, posOut
	}
	end := len(text)
	for end > 0 && (text[end-1] == ' ' || text[end-1] == '\t') {
		end--
	}
	start := end - M
	if start < 0 {
		return 0, false, posOut
	}
	if caseSensitive {
		for k := 0; k < M; k++ {
			if text[start+k] != pattern[k] {
				return 0, false, posOut
			}
		}
	} else {
		for k := 0; k < M; k++ {
			if asciiLower[text[start+k]] != pattern[k] {
				return 0, false, posOut
			}
		}
	}
	sc := M*scoreMatch + bonusBoundary*bonusFirstCharMult + (M-1)*bonusConsecutive
	if scheme == SchemePath && start >= baseOff {
		sc += M * bonusBasenameMatch
	}
	if withPos {
		for k := 0; k < M; k++ {
			posOut = append(posOut, start+k)
		}
	}
	return sc, true, posOut
}

// EqualMatch requires the entire trimmed text to match pattern.
func EqualMatch(
	text []byte,
	pattern []byte,
	caseSensitive bool,
	withPos bool,
	posOut []int,
) (int, bool, []int) {
	start := 0
	end := len(text)
	for start < end && (text[start] == ' ' || text[start] == '\t') {
		start++
	}
	for end > start && (text[end-1] == ' ' || text[end-1] == '\t') {
		end--
	}
	if end-start != len(pattern) {
		return 0, false, posOut
	}
	if caseSensitive {
		for k := 0; k < len(pattern); k++ {
			if text[start+k] != pattern[k] {
				return 0, false, posOut
			}
		}
	} else {
		for k := 0; k < len(pattern); k++ {
			if asciiLower[text[start+k]] != pattern[k] {
				return 0, false, posOut
			}
		}
	}
	sc := len(pattern)*scoreMatch + bonusBoundaryWhite*bonusFirstCharMult*2 + len(pattern)*bonusConsecutive
	if withPos {
		for k := 0; k < len(pattern); k++ {
			posOut = append(posOut, start+k)
		}
	}
	return sc, true, posOut
}
