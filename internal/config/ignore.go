package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	maxIgnoreFileBytes = 1 << 20
	maxIgnoreRules     = 4096
)

var defaultIgnorePatterns = []string{
	".~lock.*",
	"*.tmp",
	"*.part",
	"*.crdownload",
	"*.swp",
	"*~",
	".DS_Store",
	"Thumbs.db",
	".directory",
	".git/",
	".driveway.tmp.*",
}

// DefaultIgnorePatterns returns a copy of the built-in ignore patterns.
func DefaultIgnorePatterns() []string {
	out := make([]string, len(defaultIgnorePatterns))
	copy(out, defaultIgnorePatterns)
	return out
}

type ignoreRule struct {
	raw      string
	pattern  string
	dirOnly  bool
	anchored bool
	hasSlash bool
}

// IgnoreMatcher evaluates relative file and directory paths against ignore rules.
type IgnoreMatcher struct {
	rules []ignoreRule
}

// NewIgnoreMatcher builds an IgnoreMatcher by merging DefaultIgnorePatterns(),
// extraPatterns, and non-comment lines from ignoreFilePath (when non-empty and present).
func NewIgnoreMatcher(extraPatterns []string, ignoreFilePath string) (*IgnoreMatcher, error) {
	var rawPatterns []string
	rawPatterns = append(rawPatterns, defaultIgnorePatterns...)
	rawPatterns = append(rawPatterns, extraPatterns...)

	if ignoreFilePath != "" {
		filePatterns, err := readIgnoreFile(ignoreFilePath)
		if err != nil {
			return nil, err
		}
		rawPatterns = append(rawPatterns, filePatterns...)
	}

	seen := make(map[string]struct{}, len(rawPatterns))
	rules := make([]ignoreRule, 0, len(rawPatterns))

	for _, line := range rawPatterns {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, exists := seen[line]; exists {
			continue
		}
		seen[line] = struct{}{}

		if len(rules) >= maxIgnoreRules {
			return nil, fmt.Errorf("config: ignore rules exceed maximum of %d", maxIgnoreRules)
		}
		rule, err := compileRule(line)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}

	return &IgnoreMatcher{rules: rules}, nil
}

func readIgnoreFile(filePath string) ([]string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open ignore file %q: %w", filePath, err)
	}
	defer f.Close()

	var patterns []string
	lr := &io.LimitedReader{R: f, N: maxIgnoreFileBytes + 1}
	scanner := bufio.NewScanner(lr)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
		if len(patterns) > maxIgnoreRules {
			return nil, fmt.Errorf("ignore file %q exceeds maximum of %d rules", filePath, maxIgnoreRules)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read ignore file %q: %w", filePath, err)
	}
	if lr.N <= 0 {
		return nil, fmt.Errorf("ignore file %q exceeds maximum size of %d bytes", filePath, maxIgnoreFileBytes)
	}
	return patterns, nil
}

func compileRule(raw string) (ignoreRule, error) {
	p := filepath.ToSlash(raw)
	dirOnly := strings.HasSuffix(p, "/")
	if dirOnly {
		p = strings.TrimRight(p, "/")
	}
	anchored := strings.HasPrefix(p, "/")
	if anchored {
		p = strings.TrimLeft(p, "/")
	}
	if p == "" {
		return ignoreRule{}, fmt.Errorf("invalid empty ignore pattern %q", raw)
	}
	if _, err := path.Match(p, ""); err != nil {
		return ignoreRule{}, fmt.Errorf("invalid ignore pattern %q: %w", raw, err)
	}

	return ignoreRule{
		raw:      raw,
		pattern:  p,
		dirOnly:  dirOnly,
		anchored: anchored,
		hasSlash: strings.Contains(p, "/"),
	}, nil
}

// Match reports whether relPath (relative to the sync root) should be ignored.
func (m *IgnoreMatcher) Match(relPath string, isDir bool) bool {
	if m == nil {
		return false
	}

	norm := normalizeRelPath(relPath)
	if norm == "" {
		return false
	}

	parts := strings.Split(norm, "/")

	for _, rule := range m.rules {
		if matchRule(rule, norm, parts, isDir) {
			return true
		}
	}
	return false
}

func normalizeRelPath(relPath string) string {
	p := filepath.ToSlash(strings.TrimSpace(relPath))
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return p
}

func matchRule(rule ignoreRule, norm string, parts []string, isDir bool) bool {
	if rule.dirOnly {
		if rule.hasSlash || rule.anchored {
			// Match ancestor directory prefixes of norm.
			if matchPrefixes(rule.pattern, parts, len(parts)-1) {
				return true
			}
			// Match norm itself only when it is a directory.
			if isDir {
				matched, _ := path.Match(rule.pattern, norm)
				return matched
			}
			return false
		}

		// Directory name pattern without slashes (e.g. ".git/", "rascunhos/").
		// Ancestors (parts[0..len-2]) are always directories.
		for i := 0; i < len(parts)-1; i++ {
			if matched, _ := path.Match(rule.pattern, parts[i]); matched {
				return true
			}
		}
		if isDir {
			matched, _ := path.Match(rule.pattern, parts[len(parts)-1])
			return matched
		}
		return false
	}

	if rule.hasSlash || rule.anchored {
		// Relative path glob (e.g. "docs/*.tmp" or "/secret.txt").
		if matched, _ := path.Match(rule.pattern, norm); matched {
			return true
		}
		return matchPrefixes(rule.pattern, parts, len(parts)-1)
	}

	// Basename glob (e.g. "*.tmp", ".DS_Store", "secret-*.tmp").
	// Match the basename or any ancestor directory name.
	for _, seg := range parts {
		if matched, _ := path.Match(rule.pattern, seg); matched {
			return true
		}
	}
	return false
}

func matchPrefixes(pattern string, parts []string, count int) bool {
	if count <= 0 {
		return false
	}
	prefix := ""
	for i := 0; i < count; i++ {
		if i == 0 {
			prefix = parts[0]
		} else {
			prefix += "/" + parts[i]
		}
		if matched, _ := path.Match(pattern, prefix); matched {
			return true
		}
	}
	return false
}
