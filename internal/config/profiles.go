package config

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Profile composes templates for workspaces under a directory glob.
// Only the global config may declare profiles (project files are
// untrusted); a matching profile applies above global defaults and
// below the project microvm.yaml, so repo config still composes.
type Profile struct {
	Match string   `yaml:"match"` // glob, ~ expanded, ** supported
	Use   []string `yaml:"use"`   // templates to compose
}

// Matches reports whether dir (absolute) falls under the profile glob.
func (p Profile) Matches(dir string) bool {
	pattern := p.Match
	if pattern == "" {
		return false
	}
	if strings.HasPrefix(pattern, "~") {
		if expanded, err := ExpandPath(pattern); err == nil {
			pattern = expanded
		}
	}
	if !filepath.IsAbs(pattern) {
		if wd, err := os.Getwd(); err == nil {
			pattern = filepath.Join(wd, pattern)
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	return matchGlob(filepath.ToSlash(pattern), filepath.ToSlash(abs))
}

// matchGlob matches a slash-separated glob where `**` spans zero or
// more path segments and `*`/`?` stay within one segment.
func matchGlob(pattern, name string) bool {
	pp := strings.Split(pattern, "/")
	np := strings.Split(name, "/")
	var rec func(pi, ni int) bool
	rec = func(pi, ni int) bool {
		for pi < len(pp) {
			if pp[pi] == "**" {
				for k := ni; k <= len(np); k++ {
					if rec(pi+1, k) {
						return true
					}
				}
				return false
			}
			if ni >= len(np) {
				return false
			}
			ok, err := path.Match(pp[pi], np[ni])
			if err != nil || !ok {
				return false
			}
			pi++
			ni++
		}
		return ni == len(np)
	}
	return rec(0, 0)
}

// matchingProfile returns the first global profile whose glob matches
// the loaded project directory.
func (l *Loaded) matchingProfile() *Profile {
	if l.Global == nil || len(l.Global.Profiles) == 0 {
		return nil
	}
	dir := l.ProjectDir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	for i := range l.Global.Profiles {
		if l.Global.Profiles[i].Matches(dir) {
			return &l.Global.Profiles[i]
		}
	}
	return nil
}
