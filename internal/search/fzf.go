package search

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// fzf FuzzyMatchV2 scoring constants (modeled after junegunn/fzf src/algo/algo.go).
const (
	scoreMatch        = 16
	scoreGapStart     = -3
	scoreGapExtension = -1

	bonusBoundary          = 8  // word boundary after '-', '_', ' ', '.'
	bonusBoundaryDelimiter = 10 // start of filename or right after '/'
	bonusCamel123          = 7  // lower->UPPER or letter->digit transition
	bonusConsecutive       = 4  // minimum consecutive match bonus
	bonusExactCase         = 1  // exact case match bonus
	bonusBasenameMatch     = 14 // match occurred directly in file/folder basename
	firstCharMultiplier    = 2
)

var asciiLowerTable [256]byte
var asciiCharClassTable [256]uint8

const (
	classNonWord uint8 = iota
	classDelimiter
	classLower
	classUpper
	classNumber
)

func init() {
	for i := 0; i < 256; i++ {
		b := byte(i)
		if b >= 'A' && b <= 'Z' {
			asciiLowerTable[i] = b + ('a' - 'A')
			asciiCharClassTable[i] = classUpper
		} else if b >= 'a' && b <= 'z' {
			asciiLowerTable[i] = b
			asciiCharClassTable[i] = classLower
		} else if b >= '0' && b <= '9' {
			asciiLowerTable[i] = b
			asciiCharClassTable[i] = classNumber
		} else if b == '/' || b == '\\' {
			asciiLowerTable[i] = b
			asciiCharClassTable[i] = classDelimiter
		} else {
			asciiLowerTable[i] = b
			asciiCharClassTable[i] = classNonWord
		}
	}
}

// CharMask computes a 64-bit bloom/character presence bitmask over ASCII letters, digits, and common punctuation.
// Checking (entryMask & termMask) == termMask rejects non-matching items in a single CPU register instruction.
func CharMask(s string) uint64 {
	var mask uint64
	for i := 0; i < len(s); i++ {
		mask |= charBit(s[i])
	}
	return mask
}

// CharMaskBytes computes the 64-bit character bitmask for a byte slice.
func CharMaskBytes(b []byte) uint64 {
	var mask uint64
	for i := 0; i < len(b); i++ {
		mask |= charBit(b[i])
	}
	return mask
}

func charBit(c byte) uint64 {
	lc := asciiLowerTable[c]
	switch {
	case lc >= 'a' && lc <= 'z':
		return 1 << uint(lc-'a')
	case lc >= '0' && lc <= '9':
		return 1 << uint(26+(lc-'0'))
	case lc == '.':
		return 1 << 36
	case lc == '_':
		return 1 << 37
	case lc == '-':
		return 1 << 38
	case lc == '/':
		return 1 << 39
	case lc == '@':
		return 1 << 40
	case lc == ' ':
		return 1 << 41
	default:
		return 0
	}
}

// TermMode represents an fzf extended-search token operator.
type TermMode uint8

const (
	TermFuzzy  TermMode = iota // default fzf subsequence fuzzy match
	TermExact                  // 'exact contiguous substring
	TermPrefix                 // ^prefix match
	TermSuffix                 // suffix$ match
	TermEqual                  // ^exact$ match
)

// Term is a compiled fzf extended-search token.
type Term struct {
	Mode      TermMode
	Negate    bool
	Orig      []byte
	Lower     []byte
	OrigRunes []rune
	LowRunes  []rune
	Mask      uint64
	HasUpper  bool
	IsASCII   bool
}

// ParsedQuery holds ANDed groups of OR-alternative terms (matching fzf's extended search mode).
type ParsedQuery struct {
	Raw          string
	Groups       [][]Term // outer = AND, inner = OR (via "|")
	RequiredMask uint64   // bitmask intersection safe to pre-check across the whole entry
}

// ParseQuery parses an fzf extended-search query string (e.g. "itr25 .pdf$ !draft", "tax | deed").
func ParseQuery(raw string) ParsedQuery {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedQuery{Raw: raw}
	}

	fields := strings.Fields(trimmed)
	var groups [][]Term
	var currentOR []Term
	expectOR := false

	for _, tok := range fields {
		if tok == "|" {
			if len(currentOR) > 0 {
				expectOR = true
			}
			continue
		}
		term, ok := compileTerm(tok)
		if !ok {
			continue
		}
		if expectOR {
			currentOR = append(currentOR, term)
			expectOR = false
		} else {
			if len(currentOR) > 0 {
				groups = append(groups, currentOR)
			}
			currentOR = []Term{term}
		}
	}
	if len(currentOR) > 0 {
		groups = append(groups, currentOR)
	}

	var reqMask uint64
	for _, grp := range groups {
		if len(grp) == 1 && !grp[0].Negate {
			reqMask |= grp[0].Mask
		} else if len(grp) > 1 {
			// For OR groups (a | b), only bits required by EVERY non-negated branch can be required globally.
			allPos := true
			groupMask := ^uint64(0)
			for _, t := range grp {
				if t.Negate {
					allPos = false
					break
				}
				groupMask &= t.Mask
			}
			if allPos {
				reqMask |= groupMask
			}
		}
	}

	return ParsedQuery{
		Raw:          trimmed,
		Groups:       groups,
		RequiredMask: reqMask,
	}
}

func compileTerm(tok string) (Term, bool) {
	negate := false
	if strings.HasPrefix(tok, "!") && len(tok) > 1 {
		negate = true
		tok = tok[1:]
	}

	mode := TermFuzzy
	if strings.HasPrefix(tok, "'") && len(tok) > 1 {
		mode = TermExact
		tok = tok[1:]
	} else if strings.HasPrefix(tok, "^") && strings.HasSuffix(tok, "$") && len(tok) > 2 {
		mode = TermEqual
		tok = tok[1 : len(tok)-1]
	} else if strings.HasPrefix(tok, "^") && len(tok) > 1 {
		mode = TermPrefix
		tok = tok[1:]
	} else if strings.HasSuffix(tok, "$") && len(tok) > 1 {
		mode = TermSuffix
		tok = tok[:len(tok)-1]
	} else if negate {
		// In fzf extended search, "!foo" performs inverse exact-substring matching rather than inverse subsequence.
		mode = TermExact
	}

	if tok == "" {
		return Term{}, false
	}

	isASCII := true
	hasUpper := false
	for i := 0; i < len(tok); i++ {
		if tok[i] >= utf8.RuneSelf {
			isASCII = false
		} else if tok[i] >= 'A' && tok[i] <= 'Z' {
			hasUpper = true
		}
	}

	t := Term{
		Mode:     mode,
		Negate:   negate,
		Orig:     []byte(tok),
		IsASCII:  isASCII,
		HasUpper: hasUpper,
		Mask:     CharMask(tok),
	}

	if isASCII {
		low := make([]byte, len(tok))
		for i := 0; i < len(tok); i++ {
			low[i] = asciiLowerTable[tok[i]]
		}
		t.Lower = low
	} else {
		origR := []rune(tok)
		lowR := make([]rune, len(origR))
		for i, r := range origR {
			if unicode.IsUpper(r) {
				hasUpper = true
			}
			lowR[i] = unicode.ToLower(r)
		}
		t.HasUpper = hasUpper
		t.OrigRunes = origR
		t.LowRunes = lowR
		t.Lower = []byte(strings.ToLower(tok))
	}
	return t, true
}

func isBytesASCII(b []byte) bool {
	var acc byte
	for i := 0; i < len(b); i++ {
		acc |= b[i]
	}
	return acc < utf8.RuneSelf
}

func asciiPosBonus(prevClass, currClass uint8) int16 {
	if currClass > classDelimiter {
		switch prevClass {
		case classDelimiter:
			return bonusBoundaryDelimiter
		case classNonWord:
			return bonusBoundary
		case classLower:
			if currClass == classUpper || currClass == classNumber {
				return bonusCamel123
			}
		case classNumber:
			if currClass != classNumber {
				return bonusCamel123
			}
		}
	}
	if prevClass == classDelimiter || prevClass == classNonWord {
		return bonusBoundary
	}
	return 0
}

func posBonusAtASCII(text []byte, idx int) int16 {
	currClass := asciiCharClassTable[text[idx]]
	if idx == 0 {
		return bonusBoundaryDelimiter
	}
	return asciiPosBonus(asciiCharClassTable[text[idx-1]], currClass)
}

// MatchTermBytes evaluates a single Term against text.
// When wantPositions is false (during the 1,000,000-item parallel scan), it performs zero heap allocations.
func MatchTermBytes(text []byte, term Term, isBasename bool, wantPositions bool) (int, bool, []int) {
	if len(term.Orig) == 0 {
		return 0, true, nil
	}
	if len(text) == 0 {
		return 0, false, nil
	}

	if term.IsASCII && isBytesASCII(text) {
		score, ok, pos := matchTermASCII(text, term, wantPositions)
		if !ok {
			return 0, false, nil
		}
		if isBasename {
			score += bonusBasenameMatch
			// Mild compactness bonus so shorter exact filenames outrank long noisy names on ties.
			if len(text) < 48 {
				score += (48 - len(text)) / 8
			}
		}
		return score, true, pos
	}

	score, ok, pos := matchTermUnicode(string(text), term, wantPositions)
	if !ok {
		return 0, false, nil
	}
	if isBasename {
		score += bonusBasenameMatch
	}
	return score, true, pos
}

func matchTermASCII(text []byte, term Term, wantPositions bool) (int, bool, []int) {
	pat := term.Lower
	M := len(pat)
	N := len(text)
	if M > N {
		return 0, false, nil
	}

	switch term.Mode {
	case TermEqual:
		if N != M {
			return 0, false, nil
		}
		for i := 0; i < M; i++ {
			if asciiLowerTable[text[i]] != pat[i] {
				return 0, false, nil
			}
		}
		score := M*scoreMatch + int(bonusBoundaryDelimiter)*firstCharMultiplier + (M-1)*bonusBoundaryDelimiter
		return score, true, buildRangePositions(0, M, wantPositions)

	case TermPrefix:
		for i := 0; i < M; i++ {
			if asciiLowerTable[text[i]] != pat[i] {
				return 0, false, nil
			}
		}
		score := M*scoreMatch + int(bonusBoundaryDelimiter)*firstCharMultiplier + (M-1)*bonusConsecutive
		return score, true, buildRangePositions(0, M, wantPositions)

	case TermSuffix:
		start := N - M
		for i := 0; i < M; i++ {
			if asciiLowerTable[text[start+i]] != pat[i] {
				return 0, false, nil
			}
		}
		b0 := int(posBonusAtASCII(text, start))
		score := M*scoreMatch + b0*firstCharMultiplier + (M-1)*bonusConsecutive
		return score, true, buildRangePositions(start, M, wantPositions)

	case TermExact:
		bestIdx := -1
		bestScore := -1
		p0 := pat[0]
		limit := N - M
		for i := 0; i <= limit; i++ {
			if asciiLowerTable[text[i]] != p0 {
				continue
			}
			ok := true
			for j := 1; j < M; j++ {
				if asciiLowerTable[text[i+j]] != pat[j] {
					ok = false
					break
				}
			}
			if ok {
				b0 := int(posBonusAtASCII(text, i))
				sc := M*scoreMatch + b0*firstCharMultiplier + (M-1)*bonusConsecutive
				if term.HasUpper && text[i] == term.Orig[0] {
					sc += bonusExactCase
				}
				if sc > bestScore {
					bestScore = sc
					bestIdx = i
				}
				if b0 == bonusBoundaryDelimiter {
					break
				}
			}
		}
		if bestIdx < 0 {
			return 0, false, nil
		}
		return bestScore, true, buildRangePositions(bestIdx, M, wantPositions)
	}

	// --- TermFuzzy (fzf FuzzyMatchV2) ---
	if M == 1 {
		target := pat[0]
		orig0 := term.Orig[0]
		bestIdx := -1
		bestScore := -1
		for i := 0; i < N; i++ {
			if asciiLowerTable[text[i]] == target {
				sc := scoreMatch + int(posBonusAtASCII(text, i))*firstCharMultiplier
				if term.HasUpper && text[i] == orig0 {
					sc += bonusExactCase
				}
				if sc > bestScore {
					bestScore = sc
					bestIdx = i
					if sc >= scoreMatch+bonusBoundaryDelimiter*firstCharMultiplier {
						break
					}
				}
			}
		}
		if bestIdx < 0 {
			return 0, false, nil
		}
		return bestScore, true, buildRangePositions(bestIdx, 1, wantPositions)
	}

	// Phase 1: Fast forward subsequence verification
	pIdx := 0
	firstStart := -1
	firstEnd := -1
	for i := 0; i < N; i++ {
		if asciiLowerTable[text[i]] == pat[pIdx] {
			if pIdx == 0 {
				firstStart = i
			}
			pIdx++
			if pIdx == M {
				firstEnd = i
				break
			}
		}
	}
	if pIdx < M {
		return 0, false, nil
	}

	// Fast path: contiguous match right at start/delimiter (cannot be beaten!)
	if firstEnd-firstStart+1 == M && (firstStart == 0 || asciiCharClassTable[text[firstStart-1]] == classDelimiter) {
		sc := M*scoreMatch + bonusBoundaryDelimiter*firstCharMultiplier + (M-1)*bonusBoundaryDelimiter
		if term.HasUpper {
			for j := 0; j < M; j++ {
				if text[firstStart+j] == term.Orig[j] {
					sc += bonusExactCase
				}
			}
		}
		return sc, true, buildRangePositions(firstStart, M, wantPositions)
	}

	// Find last possible end position for optimal DP window
	lastEnd := firstEnd
	lastChar := pat[M-1]
	for i := N - 1; i > firstEnd; i-- {
		if asciiLowerTable[text[i]] == lastChar {
			lastEnd = i
			break
		}
	}

	winLen := lastEnd - firstStart + 1
	// Stack-allocated Smith-Waterman fzf alignment (0 heap allocations!) when window fits in fixed stack arrays
	if !wantPositions && winLen <= 192 && M <= 48 {
		return fzfDPScoreOnlyASCII(text, firstStart, winLen, pat, term.Orig, term.HasUpper), true, nil
	}

	if wantPositions && winLen <= 256 && M <= 64 {
		sc, pos := fzfDPWithPositionsASCII(text, firstStart, winLen, pat, term.Orig, term.HasUpper)
		return sc, true, pos
	}

	// Fallback for unusually long strings (>192 chars): backward tighten from firstEnd (fzf FuzzyMatchV1 tight span)
	return fzfGreedyTightASCII(text, firstEnd, pat, term.Orig, term.HasUpper, wantPositions)
}

func fzfDPScoreOnlyASCII(text []byte, offset, W int, pat, orig []byte, hasUpper bool) int {
	M := len(pat)
	var bonus [192]int16
	var T [192]byte
	for j := 0; j < W; j++ {
		idx := offset + j
		T[j] = asciiLowerTable[text[idx]]
		bonus[j] = posBonusAtASCII(text, idx)
	}

	const negInf int16 = -30000
	var H [192]int16
	var C [192]int16

	// Row 0 (first pattern char)
	p0 := pat[0]
	o0 := orig[0]
	bestPrev := negInf
	inGap := false
	for j := 0; j < W; j++ {
		if T[j] == p0 {
			sc := int16(scoreMatch) + bonus[j]*firstCharMultiplier
			if hasUpper && text[offset+j] == o0 {
				sc += bonusExactCase
			}
			H[j] = sc
			C[j] = 1
			if sc > bestPrev {
				bestPrev = sc
				inGap = false
			} else if bestPrev != negInf {
				if inGap {
					bestPrev += scoreGapExtension
				} else {
					bestPrev += scoreGapStart
					inGap = true
				}
			}
		} else {
			if bestPrev != negInf {
				if inGap {
					bestPrev += scoreGapExtension
				} else {
					bestPrev += scoreGapStart
					inGap = true
				}
			}
			H[j] = negInf
			C[j] = 0
		}
	}

	// Rows 1..M-1
	for i := 1; i < M; i++ {
		pi := pat[i]
		oi := orig[i]
		var nextH [192]int16
		var nextC [192]int16
		for j := 0; j < i; j++ {
			nextH[j] = negInf
		}

		// Track best running gap-penalized score from row i-1 across columns < j
		runScore := negInf
		gapOpen := false
		if i-1 < W && H[i-1] > negInf/2 {
			runScore = H[i-1]
		}

		for j := i; j < W; j++ {
			// Candidate 1: consecutive match from (i-1, j-1)
			diagH := H[j-1]
			// Candidate 2: gapped match from best k < j-1 (maintained in runScore)
			var gapCand int16 = negInf
			if j > i && runScore > negInf/2 {
				if gapOpen {
					runScore += scoreGapExtension
				} else {
					runScore += scoreGapStart
					gapOpen = true
				}
				gapCand = runScore
			}

			// Update runScore with H[j-1] for future columns > j
			if diagH > runScore {
				runScore = diagH
				gapOpen = false
			}

			if T[j] != pi {
				nextH[j] = negInf
				nextC[j] = 0
				continue
			}

			var s1 int16 = negInf
			var c1 int16
			if diagH > negInf/2 {
				cb := bonus[j]
				if cb < bonusConsecutive {
					cb = bonusConsecutive
				}
				// Carry delimiter/boundary streak bonus like fzf
				firstStreakIdx := j - int(C[j-1])
				if firstStreakIdx >= 0 && bonus[firstStreakIdx] > cb {
					cb = bonus[firstStreakIdx]
				}
				s1 = diagH + scoreMatch + cb
				c1 = C[j-1] + 1
			}

			var s2 int16 = negInf
			if gapCand > negInf/2 {
				s2 = gapCand + scoreMatch + bonus[j]
			}

			var best int16
			if s1 >= s2 {
				best = s1
				nextC[j] = c1
			} else {
				best = s2
				nextC[j] = 1
			}
			if best > negInf/2 && hasUpper && text[offset+j] == oi {
				best += bonusExactCase
			}
			nextH[j] = best
		}
		H = nextH
		C = nextC
	}

	maxScore := int(negInf)
	for j := M - 1; j < W; j++ {
		if int(H[j]) > maxScore {
			maxScore = int(H[j])
		}
	}
	return maxScore
}

func fzfDPWithPositionsASCII(text []byte, offset, W int, pat, orig []byte, hasUpper bool) (int, []int) {
	M := len(pat)
	bonus := make([]int16, W)
	T := make([]byte, W)
	for j := 0; j < W; j++ {
		idx := offset + j
		T[j] = asciiLowerTable[text[idx]]
		bonus[j] = posBonusAtASCII(text, idx)
	}

	const negInf int16 = -30000
	H := make([]int16, M*W)
	prevCol := make([]int16, M*W)
	C := make([]int16, W)

	for k := range H {
		H[k] = negInf
		prevCol[k] = -1
	}

	for j := 0; j < W; j++ {
		if T[j] == pat[0] {
			sc := int16(scoreMatch) + bonus[j]*firstCharMultiplier
			if hasUpper && text[offset+j] == orig[0] {
				sc += bonusExactCase
			}
			H[j] = sc
			C[j] = 1
		}
	}

	for i := 1; i < M; i++ {
		nextC := make([]int16, W)
		prevRow := (i - 1) * W
		currRow := i * W

		bestK := int16(-1)
		runScore := negInf
		gapOpen := false
		if H[prevRow+i-1] > negInf/2 {
			runScore = H[prevRow+i-1]
			bestK = int16(i - 1)
		}

		for j := i; j < W; j++ {
			diagH := H[prevRow+j-1]
			var gapCand int16 = negInf
			gapSrc := bestK
			if j > i && runScore > negInf/2 {
				if gapOpen {
					runScore += scoreGapExtension
				} else {
					runScore += scoreGapStart
					gapOpen = true
				}
				gapCand = runScore
				gapSrc = bestK
			}

			if diagH > runScore {
				runScore = diagH
				bestK = int16(j - 1)
				gapOpen = false
			}

			if T[j] != pat[i] {
				continue
			}

			var s1 int16 = negInf
			var c1 int16
			if diagH > negInf/2 {
				cb := bonus[j]
				if cb < bonusConsecutive {
					cb = bonusConsecutive
				}
				firstStreakIdx := j - int(C[j-1])
				if firstStreakIdx >= 0 && bonus[firstStreakIdx] > cb {
					cb = bonus[firstStreakIdx]
				}
				s1 = diagH + scoreMatch + cb
				c1 = C[j-1] + 1
			}

			var s2 int16 = negInf
			if gapCand > negInf/2 {
				s2 = gapCand + scoreMatch + bonus[j]
			}

			if s1 >= s2 && s1 > negInf/2 {
				sc := s1
				if hasUpper && text[offset+j] == orig[i] {
					sc += bonusExactCase
				}
				H[currRow+j] = sc
				prevCol[currRow+j] = int16(j - 1)
				nextC[j] = c1
			} else if s2 > negInf/2 {
				sc := s2
				if hasUpper && text[offset+j] == orig[i] {
					sc += bonusExactCase
				}
				H[currRow+j] = sc
				prevCol[currRow+j] = gapSrc
				nextC[j] = 1
			}
		}
		C = nextC
	}

	lastRow := (M - 1) * W
	bestJ := M - 1
	bestSc := H[lastRow+bestJ]
	for j := M; j < W; j++ {
		if H[lastRow+j] > bestSc {
			bestSc = H[lastRow+j]
			bestJ = j
		}
	}

	pos := make([]int, M)
	currJ := bestJ
	for i := M - 1; i >= 0; i-- {
		pos[i] = offset + currJ
		if i > 0 {
			currJ = int(prevCol[i*W+currJ])
			if currJ < 0 {
				currJ = 0
			}
		}
	}
	return int(bestSc), pos
}

func fzfGreedyTightASCII(text []byte, endIdx int, pat, orig []byte, hasUpper bool, wantPos bool) (int, bool, []int) {
	M := len(pat)
	var stackIdx [128]int
	var idxSlice []int
	if M <= len(stackIdx) {
		idxSlice = stackIdx[:M]
	} else {
		idxSlice = make([]int, M)
	}

	p := M - 1
	for i := endIdx; i >= 0 && p >= 0; i-- {
		if asciiLowerTable[text[i]] == pat[p] {
			idxSlice[p] = i
			p--
		}
	}
	if p >= 0 {
		return 0, false, nil
	}

	score := 0
	for k := 0; k < M; k++ {
		pos := idxSlice[k]
		b := int(posBonusAtASCII(text, pos))
		if k == 0 {
			score += scoreMatch + b*firstCharMultiplier
		} else {
			gap := pos - idxSlice[k-1] - 1
			if gap == 0 {
				if b < bonusConsecutive {
					b = bonusConsecutive
				}
				score += scoreMatch + b
			} else {
				score += scoreGapStart + (gap-1)*scoreGapExtension + scoreMatch + b
			}
		}
		if hasUpper && text[pos] == orig[k] {
			score += bonusExactCase
		}
	}

	if !wantPos {
		return score, true, nil
	}
	out := make([]int, M)
	copy(out, idxSlice)
	return score, true, out
}

func matchTermUnicode(text string, term Term, wantPositions bool) (int, bool, []int) {
	runes := []rune(text)
	pat := term.LowRunes
	if len(pat) == 0 {
		pat = []rune(string(term.Lower))
	}
	M := len(pat)
	N := len(runes)
	if M > N {
		return 0, false, nil
	}

	lowText := make([]rune, N)
	for i, r := range runes {
		lowText[i] = unicode.ToLower(r)
	}

	switch term.Mode {
	case TermEqual:
		if N != M {
			return 0, false, nil
		}
		for i := 0; i < M; i++ {
			if lowText[i] != pat[i] {
				return 0, false, nil
			}
		}
		return M*scoreMatch + bonusBoundaryDelimiter*2, true, runeToUTF16Positions(runes, buildRangePositions(0, M, wantPositions))

	case TermPrefix:
		for i := 0; i < M; i++ {
			if lowText[i] != pat[i] {
				return 0, false, nil
			}
		}
		return M*scoreMatch + bonusBoundaryDelimiter*2, true, runeToUTF16Positions(runes, buildRangePositions(0, M, wantPositions))

	case TermSuffix:
		start := N - M
		for i := 0; i < M; i++ {
			if lowText[start+i] != pat[i] {
				return 0, false, nil
			}
		}
		return M*scoreMatch + bonusConsecutive*M, true, runeToUTF16Positions(runes, buildRangePositions(start, M, wantPositions))

	case TermExact:
		for i := 0; i <= N-M; i++ {
			ok := true
			for j := 0; j < M; j++ {
				if lowText[i+j] != pat[j] {
					ok = false
					break
				}
			}
			if ok {
				return M*scoreMatch + bonusConsecutive*M, true, runeToUTF16Positions(runes, buildRangePositions(i, M, wantPositions))
			}
		}
		return 0, false, nil
	}

	p := 0
	endIdx := -1
	for i := 0; i < N; i++ {
		if lowText[i] == pat[p] {
			p++
			if p == M {
				endIdx = i
				break
			}
		}
	}
	if p < M {
		return 0, false, nil
	}

	idxSlice := make([]int, M)
	p = M - 1
	for i := endIdx; i >= 0 && p >= 0; i-- {
		if lowText[i] == pat[p] {
			idxSlice[p] = i
			p--
		}
	}

	score := 0
	for k := 0; k < M; k++ {
		pos := idxSlice[k]
		if k == 0 {
			b := 0
			if pos == 0 || runes[pos-1] == '/' {
				b = bonusBoundaryDelimiter
			} else if !unicode.IsLetter(runes[pos-1]) && !unicode.IsNumber(runes[pos-1]) {
				b = bonusBoundary
			}
			score += scoreMatch + b*firstCharMultiplier
		} else {
			gap := pos - idxSlice[k-1] - 1
			if gap == 0 {
				score += scoreMatch + bonusConsecutive
			} else {
				score += scoreGapStart + (gap-1)*scoreGapExtension + scoreMatch
			}
		}
	}

	if !wantPositions {
		return score, true, nil
	}
	return score, true, runeToUTF16Positions(runes, idxSlice)
}

func buildRangePositions(start, count int, want bool) []int {
	if !want {
		return nil
	}
	out := make([]int, count)
	for i := 0; i < count; i++ {
		out[i] = start + i
	}
	return out
}

// runeToUTF16Positions converts Go rune offsets to JavaScript UTF-16 code unit indices so surrogate pairs highlight cleanly.
func runeToUTF16Positions(runes []rune, runePositions []int) []int {
	if len(runePositions) == 0 {
		return nil
	}
	out := make([]int, len(runePositions))
	u16Off := 0
	pIdx := 0
	for rIdx, r := range runes {
		for pIdx < len(runePositions) && runePositions[pIdx] == rIdx {
			out[pIdx] = u16Off
			pIdx++
		}
		if pIdx >= len(runePositions) {
			break
		}
		if r > 0xFFFF {
			u16Off += 2
		} else {
			u16Off++
		}
	}
	return out
}
