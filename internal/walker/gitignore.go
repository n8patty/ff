package walker

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

type ignoreRule struct {
	pattern  string
	negated  bool
	dirOnly  bool
	anchored bool // matches relative to baseDir (had leading / or internal /)
}

// ignoreChain is an immutable linked list of .gitignore rule sets from root down to a directory.
type ignoreChain struct {
	parent  *ignoreChain
	baseRel string // relative path from walk root ("" for root)
	rules   []ignoreRule
}

func loadGitignore(parent *ignoreChain, dirPath, baseRel string) *ignoreChain {
	f, err := os.Open(filepath.Join(dirPath, ".gitignore"))
	if err != nil {
		return parent
	}
	defer f.Close()

	var rules []ignoreRule
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), " \t\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Unescape leading \# or \!
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if line == "" {
			continue
		}

		dirOnly := false
		if strings.HasSuffix(line, "/") {
			dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}

		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = strings.TrimLeft(line, "/")
		} else if strings.Contains(line, "/") {
			anchored = true
		}

		if line == "" {
			continue
		}

		rules = append(rules, ignoreRule{
			pattern:  line,
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: anchored,
		})
	}

	if len(rules) == 0 {
		return parent
	}
	return &ignoreChain{
		parent:  parent,
		baseRel: baseRel,
		rules:   rules,
	}
}

// isIgnored evaluates the chain from root to deepest directory so later rules
// (and negations) override earlier ones, matching gitignore semantics.
func (c *ignoreChain) isIgnored(relPath, baseName string, isDir bool) bool {
	if c == nil {
		return false
	}
	ignored := c.parent.isIgnored(relPath, baseName, isDir)

	// Compute path relative to c.baseRel
	subRel := relPath
	if c.baseRel != "" {
		if strings.HasPrefix(relPath, c.baseRel+"/") {
			subRel = relPath[len(c.baseRel)+1:]
		} else {
			return ignored
		}
	}

	for i := range c.rules {
		r := &c.rules[i]
		if r.dirOnly && !isDir {
			continue
		}
		var matched bool
		if r.anchored {
			matched = matchPathGlob(r.pattern, subRel)
		} else {
			matched = matchSingleGlob(r.pattern, baseName)
		}
		if matched {
			ignored = !r.negated
		}
	}
	return ignored
}

// matchPathGlob matches a pattern that may contain "/" and "**" against a slash-separated path.
func matchPathGlob(pat, path string) bool {
	if !strings.Contains(pat, "**") {
		return matchSlashGlob(pat, path)
	}
	patParts := strings.Split(pat, "/")
	pathParts := strings.Split(path, "/")
	return matchParts(patParts, pathParts)
}

func matchParts(pat, path []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive **
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(path); i++ {
				if matchParts(pat[1:], path[i:]) {
					return true
				}
			}
			return false
		}
		if len(path) == 0 {
			return false
		}
		if !matchSingleGlob(pat[0], path[0]) {
			return false
		}
		pat = pat[1:]
		path = path[1:]
	}
	return len(path) == 0
}

// matchSlashGlob matches a pattern with "/" (no "**") where "*" does not cross "/".
func matchSlashGlob(pat, str string) bool {
	pi, si := 0, 0
	starP, starS := -1, -1

	for si < len(str) {
		if pi < len(pat) && (pat[pi] == '?' && str[si] != '/' || pat[pi] == str[si]) {
			pi++
			si++
		} else if pi < len(pat) && pat[pi] == '*' {
			starP = pi
			starS = si
			pi++
		} else if starP != -1 && str[starS] != '/' {
			starS++
			si = starS
			pi = starP + 1
		} else {
			return false
		}
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

// matchSingleGlob matches a filename pattern (supporting *, ?, [abc], [a-z], [!a-z])
// without allocations or regexes.
func matchSingleGlob(pat, name string) bool {
	pi, si := 0, 0
	starP, starS := -1, -1

	for si < len(name) {
		if pi < len(pat) {
			c := pat[pi]
			if c == '*' {
				starP = pi
				starS = si
				pi++
				continue
			}
			if c == '?' || c == name[si] {
				pi++
				si++
				continue
			}
			if c == '[' {
				if nextP, ok := matchCharClass(pat[pi:], name[si]); ok {
					pi += nextP
					si++
					continue
				}
			}
		}
		if starP != -1 {
			starS++
			si = starS
			pi = starP + 1
			continue
		}
		return false
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

func matchCharClass(pat string, ch byte) (int, bool) {
	if len(pat) < 2 || pat[0] != '[' {
		return 0, false
	}
	i := 1
	neg := false
	if i < len(pat) && (pat[i] == '!' || pat[i] == '^') {
		neg = true
		i++
	}
	matched := false
	first := true
	for i < len(pat) {
		if pat[i] == ']' && !first {
			if neg {
				return i + 1, !matched
			}
			return i + 1, matched
		}
		first = false
		if i+2 < len(pat) && pat[i+1] == '-' && pat[i+2] != ']' {
			if ch >= pat[i] && ch <= pat[i+2] {
				matched = true
			}
			i += 3
		} else {
			if ch == pat[i] {
				matched = true
			}
			i++
		}
	}
	return 0, false
}
