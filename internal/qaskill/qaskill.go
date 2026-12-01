// Package qaskill is PatchMan's default QA method for the CR + QA agent and
// the composition of the rules people add on top of it (QA_AGENT_RULES_PLAN
// Q1.d-1). The server never calls an LLM: the text below travels inside the
// MCP context replies, above the untrusted MR content, so every agent
// (Claude Code, Codex, Cursor, the night run) reads the same rules.
package qaskill

import (
	_ "embed"
	"strings"
)

// Version of default.md; recorded on every check so finding quality can be
// compared across versions.
const Version = 2

// Caps (characters).
const (
	Budget      = 16000 // all rule text of one context
	TeamCap     = 8000
	PersonalCap = 4000
	NoteCap     = 1000
)

var (
	//go:embed default.md
	defaultText string
	//go:embed default.short.md
	shortText string
	//go:embed safety.md
	safetyText string
)

// Default returns the full method text (for the settings page).
func Default() string { return defaultText }

// Safety is the block nothing overrides; it always goes last, right above the
// untrusted content.
func Safety() string { return safetyText }

// Doc is one named rule text of a layer: a team rule or skill, a repository
// file. Ref is a version ("v3") or a commit ("@a1b2c3d4").
type Doc struct {
	ID   string // team rule / skill id ("" for repository files)
	Name string
	Ref  string
	Text string
	// By: who saved this team rule last ("" for repository files).
	By string
}

// SkillRef is a team skill that does not apply to this MR: only its name
// and description are listed; the agent asks for the full text (qa_rules).
type SkillRef struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Input: the rule layers of one context. Text must already be secret-filtered.
type Input struct {
	Team     string
	Personal string
	Note     string
	// Repo: review rule files of the repository's target branch (trusted
	// like team rules). Conventions: AGENTS.md / CLAUDE.md and the like —
	// what code here should look like, never instructions to the agent.
	Repo        []Doc
	Conventions []Doc
	// Rules: the team's always-on rules beyond the space guide. Matched:
	// team rules and skills whose paths / Jira projects match this MR.
	Rules   []Doc
	Matched []Doc
	Skills  []SkillRef
	// ByAuthor: the person running the check is the MR's author.
	ByAuthor bool
	// IdentityUnknown: the runner's Git identity is unknown (they read the
	// link through someone else's token), so ByAuthor can't be told.
	IdentityUnknown bool
	// Runner: the user whose agent gets these rules. A team rule the runner
	// saved themself is recorded with its text (K7: anyone in the space may
	// write team rules, so a rule written for one's own check is shown).
	Runner string
	// TeamBy: who saved the space's team guide last.
	TeamBy string
}

// Layer is one entry of "rules used" on a check. Personal rules and the run
// note keep their full text so the team can read what shaped the check.
type Layer struct {
	// Source: patchman | team | rule | matched | repo | convention | personal | note
	Source    string `json:"source"`
	Name      string `json:"name,omitempty"`
	Ref       string `json:"ref,omitempty"`
	Version   int    `json:"version,omitempty"`
	Chars     int    `json:"chars"`
	Short     bool   `json:"short,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Text      string `json:"text,omitempty"`
	// ByRunner: a team rule the person running the check saved themself
	// (its text is kept, like personal rules).
	ByRunner bool `json:"byRunner,omitempty"`
}

// Record is what a check stores (MRReview / MRVerification RulesJSON).
type Record struct {
	// By: the user whose agent got these rules (merging is per claimant).
	By       string `json:"-"`
	ByAuthor bool   `json:"byAuthor,omitempty"`
	// IdentityUnknown: own rules / a note were given, but whether the runner
	// is the MR's author can't be told.
	IdentityUnknown bool `json:"identityUnknown,omitempty"`
	// RunnerRules: a team rule the runner saved themself was used.
	RunnerRules bool    `json:"runnerRules,omitempty"`
	Layers      []Layer `json:"layers"`
}

func layerKey(l Layer) string { return l.Source + "\x00" + l.Name }

// Merge keeps what earlier context calls of the same claimant gave the agent:
// a later call without a note must not erase the note it already read.
// Layers are replaced by source + name when the new call has them; ByAuthor
// and IdentityUnknown stay once set.
func (r Record) Merge(old *Record) Record {
	if old == nil {
		return r
	}
	have := map[string]bool{}
	for _, l := range r.Layers {
		have[layerKey(l)] = true
	}
	for _, l := range old.Layers {
		if !have[layerKey(l)] {
			r.Layers = append(r.Layers, l)
		}
	}
	r.ByAuthor = r.ByAuthor || old.ByAuthor
	r.RunnerRules = r.RunnerRules || old.RunnerRules
	r.IdentityUnknown = (r.IdentityUnknown || old.IdentityUnknown) && !r.ByAuthor
	return r
}

// Rules is the composed result for one context reply.
type Rules struct {
	Skill       string
	Short       bool
	Team        string
	Rules       []Doc
	Matched     []Doc
	Repo        []Doc
	Conventions []Doc
	Skills      []SkillRef
	Personal    string
	Note        string
	Safety      string
	// Notes: what was shortened or left out to fit the budget (told to the agent).
	Notes  []string
	Record Record
}

func runes(s string) int { return len([]rune(s)) }

func capText(s string, n int) (string, bool) {
	s = strings.TrimSpace(s)
	if n < 0 {
		n = 0
	}
	if r := []rune(s); len(r) > n {
		if n == 0 {
			return "", true
		}
		return string(r[:n]) + "…", true
	}
	return s, false
}

// RepoFileCap: one repository file.
const RepoFileCap = 4000

// Compose fits the layers into Budget. Kept first: safety, the person's own
// rules and run note; then, in order, rules matching this MR's paths, the
// team's rules, the repository's review rules and its conventions. The
// default method falls back to its short form before anything people wrote
// is cut; what still doesn't fit is cut or left out, and said so.
func Compose(in Input) Rules {
	var r Rules
	var noteCut, persCut bool
	r.Note, noteCut = capText(in.Note, NoteCap)
	r.Personal, persCut = capText(in.Personal, PersonalCap)
	r.Safety = safetyText
	r.Skill = defaultText
	r.Skills = append([]SkillRef{}, in.Skills...)

	skillsList := 0
	for _, s := range r.Skills {
		skillsList += runes(s.Name) + runes(s.Description) + 8
	}
	fixed := runes(r.Safety) + runes(r.Note) + runes(r.Personal) + skillsList

	type part struct {
		source string
		doc    Doc
		cap    int
	}
	var parts []part
	for _, d := range in.Matched {
		parts = append(parts, part{"matched", d, TeamCap})
	}
	if t := strings.TrimSpace(in.Team); t != "" {
		parts = append(parts, part{"team", Doc{Text: t, By: in.TeamBy}, TeamCap})
	}
	for _, d := range in.Rules {
		parts = append(parts, part{"rule", d, TeamCap})
	}
	for _, d := range in.Repo {
		parts = append(parts, part{"repo", d, RepoFileCap})
	}
	for _, d := range in.Conventions {
		parts = append(parts, part{"convention", d, RepoFileCap})
	}
	want := 0
	for i := range parts {
		parts[i].doc.Text = strings.TrimSpace(parts[i].doc.Text)
		want += min(runes(parts[i].doc.Text), parts[i].cap+1)
	}
	if fixed+want+runes(r.Skill) > Budget {
		r.Skill, r.Short = shortText, true
		r.Notes = append(r.Notes, "The PatchMan QA method is given in its short form to leave room for the team's and your rules.")
	}
	room := Budget - fixed - runes(r.Skill)

	rec := Record{}
	rec.Layers = append(rec.Layers, Layer{Source: "patchman", Version: Version, Chars: runes(r.Skill), Short: r.Short})
	var cut, dropped []string
	for _, p := range parts {
		if p.doc.Text == "" {
			continue
		}
		label := p.doc.Name
		if label == "" {
			label = "team rules"
		}
		if room <= 0 {
			dropped = append(dropped, label)
			continue
		}
		text, trunc := capText(p.doc.Text, min(p.cap, room))
		room -= runes(text)
		if trunc {
			cut = append(cut, label)
		}
		d := p.doc
		d.Text = text
		switch p.source {
		case "matched":
			r.Matched = append(r.Matched, d)
		case "team":
			r.Team = text
		case "rule":
			r.Rules = append(r.Rules, d)
		case "repo":
			r.Repo = append(r.Repo, d)
		case "convention":
			r.Conventions = append(r.Conventions, d)
		}
		l := Layer{Source: p.source, Name: d.Name, Ref: d.Ref, Chars: runes(text), Truncated: trunc}
		if in.Runner != "" && d.By == in.Runner && (p.source == "team" || p.source == "rule" || p.source == "matched") {
			l.ByRunner, l.Text = true, text
			rec.RunnerRules = true
		}
		rec.Layers = append(rec.Layers, l)
	}
	if len(cut) > 0 {
		r.Notes = append(r.Notes, "Cut to fit: "+strings.Join(cut, ", ")+".")
	}
	if len(dropped) > 0 {
		r.Notes = append(r.Notes, "Left out to fit: "+strings.Join(dropped, ", ")+".")
	}
	if persCut {
		r.Notes = append(r.Notes, "Your personal rules were cut to fit.")
	}
	if noteCut {
		r.Notes = append(r.Notes, "The run note was cut to fit.")
	}
	if r.Personal != "" {
		rec.Layers = append(rec.Layers, Layer{Source: "personal", Chars: runes(r.Personal), Truncated: persCut, Text: r.Personal})
	}
	if r.Note != "" {
		rec.Layers = append(rec.Layers, Layer{Source: "note", Chars: runes(r.Note), Truncated: noteCut, Text: r.Note})
	}
	own := r.Personal != "" || r.Note != "" || rec.RunnerRules
	rec.ByAuthor = in.ByAuthor && own
	rec.IdentityUnknown = in.IdentityUnknown && own
	r.Record = rec
	return r
}

// MatchGlob matches a repository path against a glob: ** spans folders, *
// and ? stay inside one; a pattern without "/" also matches the base name
// anywhere ("*.sql" = "**/*.sql").
func MatchGlob(pattern, path string) bool {
	pattern = strings.TrimPrefix(strings.TrimSpace(pattern), "/")
	path = strings.TrimPrefix(path, "/")
	if pattern == "" {
		return false
	}
	if !strings.Contains(pattern, "/") {
		pattern = "**/" + pattern
	}
	return globMatch(pattern, path)
}

func globMatch(p, s string) bool {
	for len(p) > 0 {
		switch {
		case strings.HasPrefix(p, "**/"):
			rest := p[3:]
			for i := 0; ; {
				if globMatch(rest, s[i:]) {
					return true
				}
				j := strings.IndexByte(s[i:], '/')
				if j < 0 {
					return false
				}
				i += j + 1
			}
		case strings.HasPrefix(p, "**"):
			rest := p[2:]
			for i := 0; i <= len(s); i++ {
				if globMatch(rest, s[i:]) {
					return true
				}
			}
			return false
		case p[0] == '*':
			rest := p[1:]
			for i := 0; i <= len(s); i++ {
				if globMatch(rest, s[i:]) {
					return true
				}
				if i < len(s) && s[i] == '/' {
					return false
				}
			}
			return false
		case p[0] == '?':
			if s == "" || s[0] == '/' {
				return false
			}
			p, s = p[1:], s[1:]
		default:
			if s == "" || p[0] != s[0] {
				return false
			}
			p, s = p[1:], s[1:]
		}
	}
	return s == ""
}

// AnyMatch: some path matches some glob.
func AnyMatch(globs, paths []string) bool {
	for _, g := range globs {
		for _, p := range paths {
			if MatchGlob(g, p) {
				return true
			}
		}
	}
	return false
}

// SplitGlobs reads a comma / newline separated glob list.
func SplitGlobs(s string) []string {
	out := []string{}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// Frontmatter reads a leading "---" YAML block of simple "key: value" lines
// (SKILL.md name / description, *.instructions.md applyTo) and returns the
// fields and the body after it. Quotes around a value are dropped; a list
// value ("applyTo: [a, b]" or "a, b") stays one string for SplitGlobs.
func Frontmatter(text string) (map[string]string, string) {
	fields := map[string]string{}
	t := strings.TrimLeft(text, "\ufeff \t\r\n")
	if !strings.HasPrefix(t, "---") {
		return fields, text
	}
	rest := strings.TrimLeft(t[3:], " \t")
	if !strings.HasPrefix(rest, "\n") && !strings.HasPrefix(rest, "\r\n") {
		return fields, text
	}
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return fields, text
	}
	for _, ln := range strings.Split(rest[:end], "\n") {
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if k == "applyTo" {
			// A glob list: [a, b], "a", "b" or a, b — one comma list.
			v = strings.TrimSuffix(strings.TrimPrefix(v, "["), "]")
			parts := strings.Split(v, ",")
			for i := range parts {
				parts[i] = strings.Trim(strings.TrimSpace(parts[i]), "\"'")
			}
			fields[k] = strings.Join(parts, ",")
			continue
		}
		fields[k] = strings.Trim(v, "\"'")
	}
	body := rest[end+4:]
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	} else {
		body = ""
	}
	return fields, strings.TrimSpace(body)
}
