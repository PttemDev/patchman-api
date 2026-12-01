package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"patchman-be/internal/models"
	"patchman-be/internal/notecards"
	"patchman-be/internal/qaskill"
)

// Team rules and skills, path rules and repository files
// (QA_AGENT_RULES_PLAN Q1.d-2).

const maxSpaceRules = 50

type qaRuleInput struct {
	Kind         *string `json:"kind"`
	Name         *string `json:"name"`
	Description  *string `json:"description"`
	Body         *string `json:"body"`
	AppliesTo    *string `json:"appliesTo"`
	JiraProjects *string `json:"jiraProjects"`
	LinkID       *string `json:"linkId"`
	Enabled      *bool   `json:"enabled"`
}

// apply validates and copies the input; a SKILL.md pasted into body fills
// name / description / appliesTo from its front matter when they are empty.
func (in qaRuleInput) apply(r *models.QARule) string {
	if in.Kind != nil {
		r.Kind = strings.TrimSpace(*in.Kind)
	}
	if r.Kind != "rule" && r.Kind != "skill" {
		return "kind must be rule or skill"
	}
	if in.Body != nil {
		fm, body := qaskill.Frontmatter(*in.Body)
		if len(fm) > 0 {
			if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
				n := fm["name"]
				in.Name = &n
			}
			if (in.Description == nil || strings.TrimSpace(*in.Description) == "") && fm["description"] != "" {
				d := fm["description"]
				in.Description = &d
			}
			if (in.AppliesTo == nil || strings.TrimSpace(*in.AppliesTo) == "") && fm["applyTo"] != "" {
				a := fm["applyTo"]
				in.AppliesTo = &a
			}
		}
		r.Body = strings.TrimSpace(body)
	}
	set := func(dst *string, v *string, max int) bool {
		if v == nil {
			return true
		}
		t := strings.TrimSpace(*v)
		if len([]rune(t)) > max {
			return false
		}
		*dst = t
		return true
	}
	if !set(&r.Name, in.Name, 120) || !set(&r.Description, in.Description, 500) || !set(&r.AppliesTo, in.AppliesTo, 2000) ||
		!set(&r.JiraProjects, in.JiraProjects, 500) || !set(&r.LinkID, in.LinkID, 36) {
		return "A field is too long"
	}
	if len([]rune(r.Body)) > qaskill.TeamCap {
		return "The text is too long (8000 characters at most)"
	}
	if r.Name == "" || r.Body == "" {
		return "name and text are required"
	}
	if r.Kind == "skill" && r.Description == "" {
		return "A skill needs a description: agents see it to decide when to read the skill"
	}
	if in.Enabled != nil {
		r.Enabled = *in.Enabled
	}
	return ""
}

// ListRules — GET /api/qa/rules?workspaceId=: the space's team rules and skills.
func (h *QASettingsHandler) ListRules(c *gin.Context) {
	userID := c.GetString("userID")
	scope, ok := qaListScope(h.db, c, userID)
	if !ok {
		return
	}
	rows := []models.QARule{}
	scope.Order("kind ASC, name ASC").Find(&rows)
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.UpdatedBy)
	}
	names := map[string]string{}
	if len(ids) > 0 {
		var us []struct{ ID, Name, Email string }
		h.db.Table("users").Select("id, name, email").Where("id IN ?", ids).Scan(&us)
		for _, u := range us {
			names[u.ID] = u.Name
			if names[u.ID] == "" {
				names[u.ID] = u.Email
			}
		}
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		b, _ := json.Marshal(r)
		var m gin.H
		_ = json.Unmarshal(b, &m)
		m["updatedByName"] = names[r.UpdatedBy]
		out = append(out, m)
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// GetRule — GET /api/qa/rules/:id (any member of the space; qa_rules).
func (h *QASettingsHandler) GetRule(c *gin.Context) {
	var r models.QARule
	if !qaLoad(h.db, c, c.GetString("userID"), c.Param("id"), &r, ViewerRole, "Rule not found") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": r})
}

// CreateRule — POST /api/qa/rules?workspaceId= (space editors).
func (h *QASettingsHandler) CreateRule(c *gin.Context) {
	userID := c.GetString("userID")
	var in qaRuleInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ws, ok := qaCreateWorkspace(h.db, c, userID)
	if !ok {
		return
	}
	var n int64
	q := h.db.Model(&models.QARule{})
	if ws != nil {
		q = q.Where("workspace_id = ?", *ws)
	} else {
		q = q.Where("user_id = ? AND (workspace_id IS NULL OR workspace_id = '')", userID)
	}
	if q.Count(&n); n >= maxSpaceRules {
		c.JSON(http.StatusBadRequest, gin.H{"error": "At most 50 rules and skills per QA space"})
		return
	}
	r := models.QARule{ID: uuid.NewString(), UserID: userID, WorkspaceID: ws, Enabled: true, Version: 1, UpdatedBy: userID}
	if msg := in.apply(&r); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	if r.LinkID != "" && !h.linkInSpace(r.LinkID, userID, ws) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "That link is not in this QA space"})
		return
	}
	if err := h.db.Create(&r).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": r})
}

// UpdateRule — PUT /api/qa/rules/:id (space editors). Every save bumps the
// version a check records.
func (h *QASettingsHandler) UpdateRule(c *gin.Context) {
	userID := c.GetString("userID")
	var r models.QARule
	if !qaLoad(h.db, c, userID, c.Param("id"), &r, EditorRole, "Rule not found") {
		return
	}
	var in qaRuleInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if msg := in.apply(&r); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	if r.LinkID != "" && !h.linkInSpace(r.LinkID, r.UserID, r.WorkspaceID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "That link is not in this QA space"})
		return
	}
	r.Version++
	r.UpdatedBy = userID
	if err := h.db.Save(&r).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": r})
}

// DeleteRule — DELETE /api/qa/rules/:id (its creator, the workspace owner or
// a team admin).
func (h *QASettingsHandler) DeleteRule(c *gin.Context) {
	userID := c.GetString("userID")
	var r models.QARule
	need := OwnerRole
	if h.db.Where("id = ? AND user_id = ?", c.Param("id"), userID).Limit(1).Find(&models.QARule{}).RowsAffected > 0 {
		need = EditorRole
	}
	if !qaLoad(h.db, c, userID, c.Param("id"), &r, need, "Rule not found") {
		return
	}
	h.db.Delete(&r)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": r.ID}})
}

func (h *QASettingsHandler) linkInSpace(linkID, userID string, ws *string) bool {
	var l models.QAProjectLink
	if h.db.Where("id = ?", linkID).Limit(1).Find(&l).RowsAffected == 0 {
		return false
	}
	if ws != nil && *ws != "" {
		return l.WorkspaceID != nil && *l.WorkspaceID == *ws
	}
	return (l.WorkspaceID == nil || *l.WorkspaceID == "") && l.UserID == userID
}

// spaceRules: the enabled rules and skills of a link's space.
func spaceRules(db *gorm.DB, link *models.QAProjectLink) []models.QARule {
	rows := []models.QARule{}
	q := db.Where("enabled = ? AND (link_id = '' OR link_id IS NULL OR link_id = ?)", true, link.ID)
	if link.WorkspaceID != nil && *link.WorkspaceID != "" {
		q = q.Where("workspace_id = ?", *link.WorkspaceID)
	} else {
		q = q.Where("user_id = ? AND (workspace_id IS NULL OR workspace_id = '')", link.UserID)
	}
	q.Order("name ASC").Find(&rows)
	return rows
}

// ruleMatches: a rule's path / Jira filters against this MR. none = it has
// no filter at all.
func ruleMatches(r models.QARule, paths []string, jiraKey string) (match, none bool) {
	globs := qaskill.SplitGlobs(r.AppliesTo)
	projects := []string{}
	for _, p := range strings.Split(r.JiraProjects, ",") {
		if p = strings.ToUpper(strings.TrimSpace(p)); p != "" {
			projects = append(projects, p)
		}
	}
	if len(globs) == 0 && len(projects) == 0 {
		return false, true
	}
	if len(globs) > 0 && !qaskill.AnyMatch(globs, paths) {
		return false, false
	}
	if len(projects) > 0 {
		prefix := strings.ToUpper(jiraKey)
		if i := strings.IndexByte(prefix, '-'); i > 0 {
			prefix = prefix[:i]
		}
		hit := false
		for _, p := range projects {
			if p == prefix {
				hit = true
			}
		}
		if !hit {
			return false, false
		}
	}
	return true, false
}

// ── repository files (target branch) ──────────────────────────────────

// Review rule files are trusted like team rules; convention files describe
// the code and never instruct the agent. Read at the MR's base commit — a
// commit of the target branch, so the MR's author can't change them.
var (
	repoRuleFiles       = []string{".patchman/qa.md", ".github/copilot-instructions.md"}
	repoInstructionsDir = ".github/instructions"
	repoConventionFiles = []string{"AGENTS.md", "CLAUDE.md", ".cursorrules"}
)

type qaRepoFile struct {
	Path       string   `json:"path"`
	Convention bool     `json:"convention"`
	ApplyTo    []string `json:"applyTo,omitempty"`
	Text       string   `json:"-"`
}

type repoFilesEntry struct {
	at    time.Time
	files []qaRepoFile
}

var (
	repoFilesMu    sync.Mutex
	repoFilesCache = map[string]repoFilesEntry{}
)

const repoFilesTTL = 6 * time.Hour

// repoFiles reads the review rule and convention files at ref (a commit:
// the cache key never goes stale, the TTL only bounds memory).
func (lc *linkCtx) repoFiles(ctx context.Context, ref string) []qaRepoFile {
	if ref == "" {
		return nil
	}
	key := lc.link.ID + "@" + ref
	repoFilesMu.Lock()
	if e, ok := repoFilesCache[key]; ok && time.Since(e.at) < repoFilesTTL {
		repoFilesMu.Unlock()
		return e.files
	}
	repoFilesMu.Unlock()

	files := []qaRepoFile{}
	failed := false // a read failed for a reason other than "no such file"
	add := func(path string, convention bool) {
		text, ok, absent := lc.readRepoFile(ctx, path, ref)
		if !ok {
			failed = failed || !absent
			return
		}
		if strings.TrimSpace(text) == "" {
			return
		}
		f := qaRepoFile{Path: path, Convention: convention}
		if strings.HasSuffix(path, ".instructions.md") {
			fm, body := qaskill.Frontmatter(text)
			f.ApplyTo = qaskill.SplitGlobs(fm["applyTo"])
			text = body
		}
		f.Text, _ = capRunes(strings.TrimSpace(text), qaskill.RepoFileCap+200)
		files = append(files, f)
	}
	for _, p := range repoRuleFiles {
		add(p, false)
	}
	names := lc.listRepoDir(ctx, repoInstructionsDir, ref)
	sort.Strings(names)
	for i, n := range names {
		if i >= 10 {
			break
		}
		if strings.HasSuffix(n, ".instructions.md") {
			add(repoInstructionsDir+"/"+n, false)
		}
	}
	for _, p := range repoConventionFiles {
		add(p, true)
	}

	if failed {
		// Not cached: a timeout / 403 / 500 must not hide the rules for hours.
		return files
	}
	repoFilesMu.Lock()
	if len(repoFilesCache) > 500 {
		repoFilesCache = map[string]repoFilesEntry{}
	}
	repoFilesCache[key] = repoFilesEntry{at: time.Now(), files: files}
	repoFilesMu.Unlock()
	return files
}

// readRepoFile: the file's text; absent = it does not exist (404).
func (lc *linkCtx) readRepoFile(ctx context.Context, path, ref string) (text string, ok, absent bool) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	var endpoint string
	if isGitHub(lc.conn) {
		repo, err := lc.ghRepo(ctx)
		if err != nil {
			return "", false, false
		}
		endpoint = lc.f.h.ghBase(lc.conn) + repo + "/contents/" + ghContentsPath(path) + "?ref=" + url.QueryEscape(ref)
	} else {
		endpoint = lc.f.glBase + projectPath(lc.link.GitProject) + "/repository/files/" + url.PathEscape(path) + "?ref=" + url.QueryEscape(ref)
	}
	if _, err := lc.f.get(ctx, endpoint, &out); err != nil {
		var re *remoteErr
		return "", false, errors.As(err, &re) && re.status == http.StatusNotFound
	}
	if out.Encoding != "base64" {
		return out.Content, true, false
	}
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return "", false, false
	}
	return string(b), true, false
}

// defaultBranch: the project's default branch ("" = unknown); cached.
func (lc *linkCtx) defaultBranch(ctx context.Context) string {
	key := "defbr|" + lc.conn.ID + "|" + strings.ToLower(lc.link.GitProject)
	if v, ok := cacheGet(key); ok {
		return v.(string)
	}
	var raw struct {
		DefaultBranch string `json:"default_branch"`
	}
	endpoint := lc.f.glBase + projectPath(lc.link.GitProject)
	if isGitHub(lc.conn) {
		repo, err := lc.ghRepo(ctx)
		if err != nil {
			return ""
		}
		endpoint = lc.f.h.ghBase(lc.conn) + repo
	}
	if _, err := lc.f.get(ctx, endpoint, &raw); err != nil || raw.DefaultBranch == "" {
		return ""
	}
	cachePut(key, raw.DefaultBranch)
	return raw.DefaultBranch
}

func (lc *linkCtx) listRepoDir(ctx context.Context, dir, ref string) []string {
	var rows []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	var endpoint string
	if isGitHub(lc.conn) {
		repo, err := lc.ghRepo(ctx)
		if err != nil {
			return nil
		}
		endpoint = lc.f.h.ghBase(lc.conn) + repo + "/contents/" + ghContentsPath(dir) + "?ref=" + url.QueryEscape(ref)
	} else {
		endpoint = lc.f.glBase + projectPath(lc.link.GitProject) + "/repository/tree?path=" + url.QueryEscape(dir) + "&ref=" + url.QueryEscape(ref) + "&per_page=50"
	}
	if _, err := lc.f.get(ctx, endpoint, &rows); err != nil {
		return nil
	}
	out := []string{}
	for _, r := range rows {
		if r.Type == "file" || r.Type == "blob" {
			out = append(out, r.Name)
		}
	}
	return out
}

// ── composing for one MR ──────────────────────────────────────────────

// mrRuleInput fills the team / repository layers of one MR's context:
// paths are the files this context shows (path rules match against them).
func (h *QARadarHandler) mrRuleInput(ctx context.Context, lc *linkCtx, snap *mrSnapshot, paths []string, red func(string) string) (in qaskill.Input, found []qaRepoFile, note string) {
	jiraKey := lc.jiraKeyOf(snap)
	for _, r := range spaceRules(h.db, &lc.link) {
		match, none := ruleMatches(r, paths, jiraKey)
		d := qaskill.Doc{ID: r.ID, Name: r.Name, Ref: "v" + strconv.Itoa(r.Version), Text: red(r.Body), By: r.UpdatedBy}
		switch {
		case r.Kind == "rule" && none:
			in.Rules = append(in.Rules, d)
		case match:
			in.Matched = append(in.Matched, d)
		case r.Kind == "skill":
			in.Skills = append(in.Skills, qaskill.SkillRef{ID: r.ID, Name: r.Name, Description: red(r.Description)})
		}
	}
	if lc.link.RepoRules == nil || *lc.link.RepoRules {
		// Only the default branch is the team's: a stacked MR (or one into
		// the author's own branch) has a base commit its author wrote, and
		// rules from there could silence the check.
		def := lc.defaultBranch(ctx)
		if def == "" || snap.TargetBranch != def {
			if def == "" {
				note = "Repository rules were not read: the project's default branch could not be determined."
			} else {
				note = "Repository rules were not read: this MR targets " + snap.TargetBranch + ", not the default branch " + def + " (its author could have written them)."
			}
			return in, found, note
		}
		ref := snap.BaseSHA
		short := ref
		if len(short) > 8 {
			short = short[:8]
		}
		for _, f := range lc.repoFiles(ctx, ref) {
			found = append(found, f)
			d := qaskill.Doc{Name: f.Path, Ref: "@" + short, Text: red(f.Text)}
			switch {
			case f.Convention:
				in.Conventions = append(in.Conventions, d)
			case len(f.ApplyTo) == 0 || qaskill.AnyMatch(f.ApplyTo, paths):
				in.Repo = append(in.Repo, d)
			}
		}
	}
	return in, found, ""
}

func filePaths(files ...[]mrFile) []string {
	out := []string{}
	for _, fs := range files {
		for _, f := range fs {
			out = append(out, f.Path)
			if f.OldPath != "" && f.OldPath != f.Path {
				out = append(out, f.OldPath)
			}
		}
	}
	return out
}

// EffectiveRules — GET /api/qa/rules/effective?linkId=&iid=[&note=]: what
// the caller's agent would be given for this MR now (a preview: nothing is
// recorded).
func (h *QARadarHandler) EffectiveRules(c *gin.Context) {
	userID := c.GetString("userID")
	iid, ok := mrIID(c, c.Query("iid"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	lc, ok := h.linkAccess(ctx, c, userID, c.Query("linkId"))
	if !ok {
		return
	}
	snap, err := lc.snapshot(ctx, iid, true)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	paths := filePaths(snap.Files)
	rules, _, found := h.composeRulesFor(ctx, c, userID, lc, snap, paths)
	out := gin.H{"paths": len(paths), "repoFiles": nonNilFiles(found), "baseSha": snap.BaseSHA}
	applyRules(out, rules)
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func nonNilFiles(f []qaRepoFile) []qaRepoFile {
	if f == nil {
		return []qaRepoFile{}
	}
	return f
}

// redactor counts secret-looking values it hides.
func redactor(n *int) func(string) string {
	return func(s string) string {
		o, k := notecards.Redact(s)
		*n += k
		return o
	}
}
