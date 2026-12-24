package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/sayaya1090/magi/internal/port"
	"github.com/sayaya1090/magi/internal/routinefiles"
)

// loadSkills reads markdown skills for a workdir from the global
// config dir and the project's .magi/skills (flat .md — first line = description,
// full body follows), plus the project's .claude/skills in the skill-creator
// directory format (<slug>/SKILL.md with a frontmatter description) — the standard
// skill-creator layout that common agent tooling and the bundled engram plugin
// produce. Unrestricted workspace experience skills join the same catalog with
// lower precedence than authored skills.
//
// Results are cached per workdir, keyed by the source dirs' mtime signature: a
// skill saved mid-session (engram writes one after a verified turn) appears at
// the next load instead of after a restart. (skill capability)
func (a *App) routineDataDir() string {
	if a.cfg.PluginDataDir != "" {
		return a.cfg.PluginDataDir
	}
	if a.plat != nil {
		return a.plat.ConfigDir()
	}
	return ""
}

func (a *App) loadSkills(workdir string) []port.Skill {
	var dirs []string
	if a.plat != nil {
		dirs = append(dirs, filepath.Join(a.plat.ConfigDir(), "skills"))
	}
	dirs = append(dirs, filepath.Join(workdir, ".magi", "skills"))
	repoSkillsDir := ""
	if repoDir := port.RoutineRepoDir(a.routineDataDir(), workdir); repoDir != "" {
		repoSkillsDir = filepath.Join(repoDir, "routines")
		dirs = append(dirs, repoSkillsDir)
	}
	claudeDir := filepath.Join(workdir, ".claude", "skills")
	experienceDir := filepath.Join(workdir, ".magi", "experience", "skills")
	learnedDir := filepath.Join(workdir, ".magi", "skills", "learned")

	signatureDirs := append(dirs, claudeDir, learnedDir, experienceDir)
	var localRoutines string
	if repoSkillsDir != "" {
		if wd, err := filepath.EvalSymlinks(workdir); err == nil && filepath.Join(wd, ".magi", "routines") != repoSkillsDir {
			localRoutines = filepath.Join(wd, ".magi", "routines")
			signatureDirs = append(signatureDirs, localRoutines)
		}
	}
	sig := dirSignature(signatureDirs)
	a.memMu.Lock()
	if a.skillCache == nil {
		a.skillCache = map[string][]port.Skill{}
	}
	if c, ok := a.skillCache[workdir]; ok && a.skillCacheSig[workdir] == sig {
		a.memMu.Unlock()
		return c
	}
	a.memMu.Unlock()

	seen := map[string]bool{}
	var skills []port.Skill
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			var data []byte
			var err error
			name := strings.TrimSuffix(e.Name(), ".md")
			if dir == repoSkillsDir {
				if !e.IsDir() {
					continue
				}
				// A local override must never advertise the shared definition's contract.
				if localRoutines != "" {
					if _, err := os.Lstat(filepath.Join(localRoutines, e.Name(), "routine.md")); !os.IsNotExist(err) {
						continue
					}
				}
				store := routinefiles.Store{Project: filepath.Dir(dir)}
				rel := "routines/" + e.Name() + "/"
				if fi, err := os.Lstat(store.Path(rel + "routine.md")); err != nil || !fi.Mode().IsRegular() {
					continue
				}
				name = e.Name() + ".routine"
				data, err = store.Read(rel + "skill.md")
			} else {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
					continue
				}
				data, err = os.ReadFile(filepath.Join(dir, e.Name()))
			}
			if seen[name] {
				continue
			}
			if err != nil {
				continue
			}
			text := strings.TrimSpace(string(data))
			if text == "" {
				continue
			}
			if isAutomaticRoutine(text) {
				continue // The routine catalog owns discovery and lifecycle visibility.
			}
			if repoSkillsDir != "" && dir == repoSkillsDir && !routineSkillFile(port.Skill{Name: name, Body: text}) {
				continue
			}
			// Frontmatter if it has any, first line otherwise.
			//
			// Both shapes are written by people and the same function already parses frontmatter
			// for the .claude/skills/<slug>/SKILL.md form twenty lines down. Reading only the
			// first line here meant a flat file written the usual way — which is with
			// frontmatter, because that is what every other skill in every other tool looks like
			// — advertised itself as "---".
			//
			// Silently, and further than it looks: that description goes into the model's prompt,
			// into `about`, and now across the network into what other machines think this
			// companion can do. Seen live, on five companions at once, every one of them.
			desc := frontmatterDescription(text)
			if desc == "" {
				desc = text
				if i := strings.IndexByte(text, '\n'); i >= 0 {
					desc = strings.TrimSpace(text[:i])
				}
			}
			seen[name] = true
			skills = append(skills, port.Skill{Name: name, Description: desc, Body: text, Priority: skillPriority(text), Observations: frontmatterObserved(text)})
		}
	}
	// Both authored and learned packages may bundle scripts and references.
	for _, packageDir := range []string{claudeDir, learnedDir} {
		if entries, err := os.ReadDir(packageDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() || seen[e.Name()] {
					continue
				}
				if strings.HasPrefix(e.Name(), ".") {
					continue // dot-dirs are not skills (e.g. .archive/ holds pruned skills)
				}
				data, err := os.ReadFile(filepath.Join(packageDir, e.Name(), "SKILL.md"))
				if err != nil {
					continue
				}
				text := strings.TrimSpace(string(data))
				if text == "" {
					continue
				}
				skill := port.Skill{Name: e.Name(), Body: text, Description: frontmatterDescription(text), Priority: skillPriority(text), Observations: frontmatterObserved(text)}
				if packageDir == learnedDir {
					learned, ok := discoveredExperienceSkill(e.Name(), text)
					if !ok {
						continue
					}
					skill = learned
				}
				seen[e.Name()] = true
				if manifest := skillResources(filepath.Join(packageDir, e.Name())); manifest != "" {
					skill.Body += "\n\n" + manifest
				}
				skills = append(skills, skill)
			}
		}
	}
	for _, learned := range []string{learnedDir, experienceDir} {
		entries, err := os.ReadDir(learned)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".md")
			if !ok || e.IsDir() || seen[name] || strings.HasPrefix(name, ".") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(learned, e.Name()))
			if err != nil {
				continue
			}
			if skill, ok := discoveredExperienceSkill(name, string(data)); ok {
				skills = append(skills, skill)
				seen[name] = true
			}
		}
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	a.memMu.Lock()
	if a.skillCacheSig == nil {
		a.skillCacheSig = map[string]string{}
	}
	a.skillCache[workdir] = skills
	a.skillCacheSig[workdir] = sig
	a.memMu.Unlock()
	return skills
}

func discoveredExperienceSkill(name, text string) (port.Skill, bool) {
	text = strings.TrimSpace(text)
	observed := ""
	if rest, ok := strings.CutPrefix(text, "---\n"); ok {
		header, _, closed := strings.Cut(rest, "\n---")
		if !closed {
			return port.Skill{}, false
		}
		for _, line := range strings.Split(header, "\n") {
			key, value, _ := strings.Cut(line, ":")
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "agent-groups":
				if strings.TrimSpace(value) != "" && strings.TrimSpace(value) != "[]" {
					return port.Skill{}, false
				}
			case "observed":
				value = strings.TrimSpace(value)
				if value != "" && strings.Trim(value, "0123456789") == "" {
					observed = ", observations: " + value
				}
			}
		}
	}
	description := frontmatterDescription(text)
	if description == "" || isAutomaticRoutine(text) {
		return port.Skill{}, false
	}
	return port.Skill{Name: name, Description: "[workspace experience" + observed + "] " + description, Body: text, Priority: 1, Observations: frontmatterObserved(text)}, true
}

// dirSignature fingerprints the skill source dirs by mtime + entry count, so the
// cache invalidates when a skill is added/changed (a dir's mtime changes when an
// entry is created/removed; SKILL.md edits are caught by the subdir mtimes too).
func dirSignature(dirs []string) string {
	var b strings.Builder
	for _, d := range dirs {
		if fi, err := os.Stat(d); err == nil {
			fmt.Fprintf(&b, "%s=%d;", d, fi.ModTime().UnixNano())
			if entries, err := os.ReadDir(d); err == nil {
				fmt.Fprintf(&b, "n%d;", len(entries))
				for _, e := range entries {
					if e.IsDir() {
						if sfi, err := os.Stat(filepath.Join(d, e.Name())); err == nil {
							fmt.Fprintf(&b, "%s=%d;", e.Name(), sfi.ModTime().UnixNano())
						}
						// An in-place SKILL.md edit bumps the FILE's mtime, not its
						// directory's — stat it too so edits invalidate the cache.
						files := []string{"SKILL.md"}
						if filepath.Base(d) == "routines" {
							files = []string{"skill.md", "routine.md"}
						}
						for _, file := range files {
							if mfi, err := os.Lstat(filepath.Join(d, e.Name(), file)); err == nil {
								fmt.Fprintf(&b, "m%d;", mfi.ModTime().UnixNano())
							}
						}
					} else if strings.HasSuffix(e.Name(), ".md") {
						// A FLAT skill is one file, and editing it in place bumps the file's mtime,
						// not the directory's — so the cache served the old body for ever while the
						// contract comment above promised otherwise (it held only for creates). Stat
						// the file too, symmetric with the SKILL.md stat above.
						if sfi, err := os.Stat(filepath.Join(d, e.Name())); err == nil {
							fmt.Fprintf(&b, "f%s=%d;", e.Name(), sfi.ModTime().UnixNano())
						}
					}
				}
			}
		}
	}
	return b.String()
}

// skillResources renders a skill directory's bundled files (everything except
// SKILL.md itself) as a manifest the model can act on: the absolute base dir
// plus relative paths, so "run scripts/setup.py" style references in the body
// resolve via the read/bash tools. Bounded, and empty for a SKILL.md-only skill.
func skillResources(dir string) string {
	const maxEntries = 50
	var files []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // unreadable entries are simply omitted
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "SKILL.md" {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if len(files) == 0 {
		return ""
	}
	sort.Strings(files)
	truncated := false
	if len(files) > maxEntries {
		files, truncated = files[:maxEntries], true
	}
	var b strings.Builder
	b.WriteString("## Bundled skill resources\n")
	b.WriteString("This skill ships auxiliary files under `" + dir + "` — when the instructions above reference a relative path, resolve it against that directory (read/run with the usual tools):\n")
	for _, f := range files {
		b.WriteString("- " + f + "\n")
	}
	if truncated {
		b.WriteString("- … (more files omitted; list the directory for the rest)\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// frontmatterDescription extracts `description:` from a leading YAML frontmatter
// block (the skill-creator trigger line); falls back to the first non-frontmatter
// content line.
func frontmatterDescription(text string) string {
	lines := strings.Split(text, "\n")
	inFront := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if i == 0 && t == "---" {
			inFront = true
			continue
		}
		if inFront {
			if t == "---" {
				inFront = false
				continue
			}
			if v, ok := strings.CutPrefix(t, "description:"); ok {
				return strings.Trim(strings.TrimSpace(v), `"`)
			}
			continue
		}
		if t != "" {
			return t
		}
	}
	return ""
}

func isAutomaticRoutine(text string) bool {
	body, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return false
	}
	header, _, ok := strings.Cut(body, "\n---\n")
	if !ok {
		return false
	}
	routine, automatic := false, false
	for _, line := range strings.Split(header, "\n") {
		key, value, _ := strings.Cut(line, ":")
		switch strings.TrimSpace(key) {
		case "kind":
			routine = strings.TrimSpace(value) == "routine"
		case "status":
			automatic = strings.TrimSpace(value) == "auto-review"
		}
	}
	return routine && automatic
}

// skillBody returns a named skill's full instructions.
func (a *App) skillBody(workdir, name string) (string, bool) {
	for _, s := range a.loadSkills(workdir) {
		if s.Name == name {
			if routineSkillFile(s) {
				_, body, _ := strings.Cut(s.Body, "\n---")
				return strings.TrimSpace(body), true
			}
			return s.Body, true
		}
	}
	if b, ok := builtinsFor(a.ClientKind(), builtinSkills)[name]; ok {
		return b.body, true
	}
	return "", false
}

// Skills is what a workspace has written procedures for.
//
// Exported for the companion MCP server, which answers "what can you be asked to do" for a
// NEIGHBOUR's workspace and must find its skills by the same rules this magi finds its own. A
// second walk would have its own idea of where a skill lives — this one already knows about the
// .claude layout and the machine-wide directory — and the two would agree until one was fixed.
func (a *App) Skills(workdir string) []port.Skill { return a.loadSkills(workdir) }

// availableSkills is what an agent of this kind is offered: the workspace skills (loadSkills) plus
// the built-ins its kind is given (builtinsFor). Built-ins are listed like the others so the model
// can reach them unprompted; a workspace skill of the same name wins.
func (a *App) availableSkills(workdir string) []port.Skill {
	disk := a.loadSkills(workdir)
	out := append([]port.Skill(nil), disk...)
	seen := map[string]bool{}
	for _, s := range disk {
		seen[s.Name] = true
	}
	for name, b := range builtinsFor(a.ClientKind(), builtinSkills) {
		if !seen[name] {
			out = append(out, port.Skill{Name: name, Description: b.description, Body: b.body, Priority: 2})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

const defaultMaxPromptSkills = 20

func (a *App) maxPromptSkills() int {
	if a.cfg.MaxPromptSkills < 0 {
		return 0 // explicitly unlimited
	}
	if a.cfg.MaxPromptSkills > 0 {
		return a.cfg.MaxPromptSkills
	}
	return defaultMaxPromptSkills
}

// skillPriority distinguishes explicitly authored skills (2) from auto-extracted
// engram skills (1) so curated skills stay visible when the prompt list is capped.
func skillPriority(text string) int {
	if strings.Contains(text, "<!-- engram:") {
		return 1
	}
	return 2
}

func frontmatterObserved(text string) int {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), "---\n")
	if !ok {
		return 0
	}
	header, _, closed := strings.Cut(rest, "\n---")
	if !closed {
		return 0
	}
	for _, line := range strings.Split(header, "\n") {
		key, value, _ := strings.Cut(line, ":")
		if strings.ToLower(strings.TrimSpace(key)) == "observed" {
			if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func skillTokens(s string) []string {
	seen := map[string]bool{}
	var out []string
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, f := range fields {
		if len([]rune(f)) < 2 || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func skillMatchScore(s port.Skill, tokens []string, includeBody bool) int {
	if len(tokens) == 0 {
		return 0
	}
	nameL := strings.ToLower(s.Name)
	descL := strings.ToLower(s.Description)
	bodyL := ""
	if includeBody {
		bodyL = strings.ToLower(s.Body)
	}
	score := 0
	for _, tok := range tokens {
		if strings.Contains(nameL, tok) {
			score += 6
		}
		if strings.Contains(descL, tok) {
			score += 2
		}
		if includeBody && strings.Contains(bodyL, tok) {
			score += 1
		}
	}
	return score
}

// selectPromptSkills chooses up to limit skills for the opening system prompt,
// prioritizing lexical relevance to query, then authored/built-in priority, then
// usage observations, then deterministic name order. The returned slice is sorted
// by Name for cache-stable prompt rendering.
func selectPromptSkills(all []port.Skill, query string, limit int) (shown []port.Skill, omitted int) {
	ordinary := make([]port.Skill, 0, len(all))
	for _, s := range all {
		if !routineSkillFile(s) {
			ordinary = append(ordinary, s)
		}
	}
	all = ordinary
	if limit <= 0 || len(all) <= limit {
		return all, 0
	}
	tokens := skillTokens(query)
	type scored struct {
		skill port.Skill
		rel   int
	}
	ranked := make([]scored, len(all))
	for i, s := range all {
		ranked[i] = scored{skill: s, rel: skillMatchScore(s, tokens, false)}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].rel != ranked[j].rel {
			return ranked[i].rel > ranked[j].rel
		}
		if ranked[i].skill.Priority != ranked[j].skill.Priority {
			return ranked[i].skill.Priority > ranked[j].skill.Priority
		}
		if ranked[i].skill.Observations != ranked[j].skill.Observations {
			return ranked[i].skill.Observations > ranked[j].skill.Observations
		}
		return ranked[i].skill.Name < ranked[j].skill.Name
	})
	shown = make([]port.Skill, limit)
	for i := 0; i < limit; i++ {
		shown[i] = ranked[i].skill
	}
	sort.Slice(shown, func(i, j int) bool { return shown[i].Name < shown[j].Name })
	return shown, len(all) - limit
}

// searchSkills searches all available skills for workdir (including skills omitted
// from the capped system prompt). Query "*" or "all" returns the full catalog up to limit.
func (a *App) searchSkills(workdir, query string, limit int) []port.Skill {
	all := a.availableSkills(workdir)
	q := strings.TrimSpace(query)
	if q == "*" || strings.EqualFold(q, "all") {
		if limit > 0 && len(all) > limit {
			return all[:limit]
		}
		return all
	}
	tokens := skillTokens(q)
	if len(tokens) == 0 {
		return nil
	}
	type scored struct {
		skill port.Skill
		score int
	}
	var hits []scored
	routineScores := map[string]int{}
	for _, h := range a.rankRoutines("", workdir, q, all) {
		routineScores[h.name+".routine"] = h.score
	}
	for _, s := range all {
		if routineSkillFile(s) {
			header, body, _ := strings.Cut(s.Body, "\n---")
			s.Body = body
			sc := routineScores[s.Name]
			if strings.Contains(header, "\nbinding: manual") || strings.Contains(header, "\nwrapper: simple") {
				nameL := strings.ToLower(s.Name)
				for _, tok := range tokens {
					if strings.Contains(nameL, tok) {
						sc += 6
					}
				}
			} else {
				var meaningful []string
				for _, tok := range tokens {
					if !routineDescStopwords[tok] {
						meaningful = append(meaningful, tok)
					}
				}
				sc += skillMatchScore(s, meaningful, true)
			}
			if sc > 0 {
				hits = append(hits, scored{skill: s, score: sc})
			}
			continue
		}
		if sc := skillMatchScore(s, tokens, true) + routineScores[s.Name]; sc > 0 {
			hits = append(hits, scored{skill: s, score: sc})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if hits[i].skill.Priority != hits[j].skill.Priority {
			return hits[i].skill.Priority > hits[j].skill.Priority
		}
		return hits[i].skill.Name < hits[j].skill.Name
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]port.Skill, len(hits))
	for i, h := range hits {
		out[i] = h.skill
	}
	return out
}
