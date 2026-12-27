package files

import (
	"strings"
)

// Fuzzy file name matching for /find (rankList in rank.go). The query's
// characters must appear in the relative path in order, ignoring case and
// spaces. Among the paths that match, a match scores more in the file name
// than in the folders, at the start of a word, and in a run; gaps cost a
// little, and so does each folder level. A file name equal to the query,
// or starting with it, gets a bonus.

const (
	scoreMatch      = 16
	scoreInName     = 10
	scoreConsec     = 12
	scoreStart      = 8
	scoreAfterSlash = 10
	scoreAfterSep   = 7
	gapOpen         = 3
	gapExtend       = 1
	scoreExactName  = 80
	scoreNamePrefix = 60
	depthCost       = 5
	negInf          = -1 << 30
)

func isSubsequence(q []rune, s string) bool {
	i := 0
	for _, r := range s {
		if r == q[i] {
			i++
			if i == len(q) {
				return true
			}
		}
	}
	return false
}

// fuzzyScore finds the best placement of q in p (both lowercase), with an
// affine gap cost. prev and cur are scratch rows as long as p.
func fuzzyScore(q, p []rune, prev, cur []int) int {
	n := len(p)
	nameStart := 0
	for j := n - 1; j >= 0; j-- {
		if p[j] == '/' {
			nameStart = j + 1
			break
		}
	}
	bonus := func(j int) int {
		b := scoreMatch
		if j >= nameStart {
			b += scoreInName
		}
		switch {
		case j == 0 || j == nameStart:
			b += scoreStart
		case p[j-1] == '/':
			b += scoreAfterSlash
		case p[j-1] == '_' || p[j-1] == '-' || p[j-1] == '.' || p[j-1] == ' ':
			b += scoreAfterSep
		}
		return b
	}
	for j := 0; j < n; j++ {
		if p[j] == q[0] {
			prev[j] = bonus(j)
		} else {
			prev[j] = negInf
		}
	}
	for i := 1; i < len(q); i++ {
		gap := negInf
		for j := 0; j < n; j++ {
			best := negInf
			if j >= 1 && prev[j-1] > negInf {
				best = prev[j-1] + scoreConsec
			}
			if gap > best {
				best = gap
			}
			if p[j] == q[i] && best > negInf {
				cur[j] = best + bonus(j)
			} else {
				cur[j] = negInf
			}
			// From here on, q[i-1] at j-1 is reachable through a gap.
			if j >= 1 {
				g := negInf
				if gap > negInf {
					g = gap - gapExtend
				}
				if prev[j-1] > negInf && prev[j-1]-gapOpen > g {
					g = prev[j-1] - gapOpen
				}
				gap = g
			}
		}
		prev, cur = cur, prev
	}
	score := negInf
	for j := 0; j < n; j++ {
		if prev[j] > score {
			score = prev[j]
		}
	}
	for _, c := range p[:nameStart] {
		if c == '/' {
			score -= depthCost
		}
	}
	name := string(p[nameStart:])
	switch qs := string(q); {
	case name == qs:
		score += scoreExactName
	case strings.HasPrefix(name, qs):
		score += scoreNamePrefix
	}
	return score
}
