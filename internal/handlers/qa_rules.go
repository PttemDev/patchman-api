package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	patchmcp "patchman-be/internal/mcp"
	"patchman-be/internal/models"
	"patchman-be/internal/qaskill"
)

// AI rules (QA_AGENT_RULES_PLAN Q1.d-1): PatchMan's default QA method plus
// the team's rules, the person's own rules and a note for one run, composed
// into every CR + QA context reply and recorded on the check at claim time.

// maxExtraTools: the night run's launchd job allows 24 names (nightrun.rs);
// extra tools only go to runs started by hand, but stay small anyway.
const maxExtraTools = 6

// Built-in agent tools a person may add: local reading only — no shell, no
// writes and nothing that reaches the network (the agent reads untrusted
// diffs; WebFetch / WebSearch would be a way out for what it read).
var safeBuiltinTools = map[string]bool{"Skill": true, "Read": true, "Grep": true, "Glob": true}

var mcpToolName = regexp.MustCompile(`^mcp__([A-Za-z0-9_.-]{1,64})__([A-Za-z0-9_.-]{1,100})$`)

// validExtraTool: a safe built-in, or an MCP tool. A PatchMan tool must be a
// known reading one (writes stay with the CR + QA tools and with people);
// another server's tool can't be checked here — the person is told so.
func validExtraTool(name string) bool {
	if safeBuiltinTools[name] {
		return true
	}
	m := mcpToolName.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	if strings.HasPrefix(strings.ToLower(m[1]), "patchman") {
		_, ro := patchmcp.PatchManToolReadOnly(m[2])
		return ro
	}
	return true
}

func loadUserRules(db *gorm.DB, userID string) models.QAUserRules {
	var r models.QAUserRules
	db.Where("user_id = ?", userID).Limit(1).Find(&r)
	r.UserID = userID
	return r
}

func splitTools(s string) []string {
	out := []string{}
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func userRulesDTO(r models.QAUserRules) gin.H {
	return gin.H{"body": r.Body, "extraTools": splitTools(r.ExtraTools), "updatedAt": r.UpdatedAt,
		"skill": gin.H{"version": qaskill.Version, "text": qaskill.Default(), "safety": qaskill.Safety()},
		"caps":  gin.H{"personal": qaskill.PersonalCap, "note": qaskill.NoteCap, "team": qaskill.TeamCap, "extraTools": maxExtraTools}}
}

// MyRules — GET /api/qa/my-rules: the caller's own rules, plus the default
// method text for the settings page.
func (h *QASettingsHandler) MyRules(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": userRulesDTO(loadUserRules(h.db, c.GetString("userID")))})
}

type myRulesInput struct {
	Body       *string   `json:"body"`
	ExtraTools *[]string `json:"extraTools"`
}

// PutMyRules — PUT /api/qa/my-rules {body?, extraTools?}.
func (h *QASettingsHandler) PutMyRules(c *gin.Context) {
	userID := c.GetString("userID")
	var in myRulesInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	r := loadUserRules(h.db, userID)
	if in.Body != nil {
		b := strings.TrimSpace(*in.Body)
		if len([]rune(b)) > qaskill.PersonalCap {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Your rules are too long"})
			return
		}
		r.Body = b
	}
	if in.ExtraTools != nil {
		seen, tools := map[string]bool{}, []string{}
		for _, t := range *in.ExtraTools {
			t = strings.TrimSpace(t)
			if t == "" || seen[t] {
				continue
			}
			if !validExtraTool(t) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Not allowed as an extra tool: " + t + " (allowed: Skill, Read, Grep, Glob, a reading PatchMan tool, or another MCP server's tool as mcp__<server>__<tool> — PatchMan can't check what those do)"})
				return
			}
			seen[t] = true
			tools = append(tools, t)
		}
		if len(tools) > maxExtraTools {
			c.JSON(http.StatusBadRequest, gin.H{"error": "At most 6 extra tools"})
			return
		}
		r.ExtraTools = strings.Join(tools, ",")
	}
	r.UpdatedAt = time.Now().UTC()
	if err := h.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&r).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": userRulesDTO(r)})
}

// composeRulesFor builds the rule layers for one context reply: the space's
// team rules and skills matched against paths, the repository's files, the
// caller's own rules and the run note (?note=). author is the MR's author,
// so a check its own author shaped is marked on the round.
func (h *QARadarHandler) composeRulesFor(ctx context.Context, c *gin.Context, userID string, lc *linkCtx, snap *mrSnapshot, paths []string) (qaskill.Rules, int, []qaRepoFile) {
	n := 0
	red := redactor(&n)
	in, found, repoNote := h.mrRuleInput(ctx, lc, snap, paths, red)
	set := loadQASettings(h.db, userID, lc.ws)
	in.Team = red(set.ReviewGuide)
	in.TeamBy = set.GuideUpdatedBy
	in.Runner = userID
	in.Personal = red(loadUserRules(h.db, userID).Body)
	in.Note = red(c.Query("note"))
	in.ByAuthor = lc.me != "" && strings.EqualFold(lc.me, snap.Author)
	in.IdentityUnknown = lc.me == ""
	r := qaskill.Compose(in)
	if repoNote != "" {
		r.Notes = append(r.Notes, repoNote)
	}
	r.Record.By = userID
	return r, n, found
}

// applyRules puts the composed rules into a context reply.
func applyRules(out gin.H, r qaskill.Rules) {
	out["skill"] = gin.H{"version": qaskill.Version, "short": r.Short, "text": r.Skill}
	out["teamGuide"] = r.Team
	out["personalRules"] = r.Personal
	out["runNote"] = r.Note
	out["safety"] = r.Safety
	out["matchedRules"] = docsOut(r.Matched)
	out["spaceRules"] = docsOut(r.Rules)
	out["repoRules"] = docsOut(r.Repo)
	out["conventions"] = docsOut(r.Conventions)
	out["otherSkills"] = append([]qaskill.SkillRef{}, r.Skills...)
	out["rulesNotes"] = append([]string{}, r.Notes...)
	out["rulesUsed"] = r.Record
}

// saveRules records on the claimed check(s) the rules its agent was given,
// merged with what earlier context calls of the same claimant recorded.
func (h *QARadarHandler) saveRules(r qaskill.Rules, reviewID, verificationID string) {
	if reviewID != "" {
		var row models.MRReview
		if h.db.Where("id = ?", reviewID).Limit(1).Find(&row).RowsAffected > 0 {
			h.db.Model(&row).Update("rules_json", mergedRules(r.Record, row.RulesJSON))
		}
	}
	if verificationID != "" {
		var row models.MRVerification
		if h.db.Where("id = ?", verificationID).Limit(1).Find(&row).RowsAffected > 0 {
			h.db.Model(&row).Update("rules_json", mergedRules(r.Record, row.RulesJSON))
		}
	}
}

func mergedRules(rec qaskill.Record, old string) string {
	if prev := rulesOf(old); prev != nil && prev.By == rec.By {
		rec = rec.Merge(prev)
	}
	b, _ := json.Marshal(storedRecord{Record: rec, By: rec.By})
	return string(b)
}

// storedRecord keeps the claimant next to the record (Record.By is not sent
// to clients).
type storedRecord struct {
	qaskill.Record
	By string `json:"by,omitempty"`
}

// recordContextRules: a context call without claim=1 from the person who
// holds the claim at head (e.g. a follow-up read with a note) is recorded too.
func (h *QARadarHandler) recordContextRules(userID string, r qaskill.Rules, linkID string, iid int64, head string, verify bool) {
	if verify {
		var v models.MRVerification
		if h.db.Where("link_id = ? AND iid = ? AND head_sha = ? AND status = ? AND claimed_by = ?", linkID, iid, head, "claimed", userID).Limit(1).Find(&v).RowsAffected > 0 {
			h.saveRules(r, "", v.ID)
		}
		return
	}
	var row models.MRReview
	if h.db.Where("link_id = ? AND iid = ? AND head_sha = ? AND status = ? AND claimed_by = ?", linkID, iid, head, "claimed", userID).Limit(1).Find(&row).RowsAffected > 0 {
		h.saveRules(r, row.ID, "")
	}
}

// rulesOf decodes a stored record (nil when the check predates Q1.d).
func docsOut(ds []qaskill.Doc) []gin.H {
	out := []gin.H{}
	for _, d := range ds {
		out = append(out, gin.H{"id": d.ID, "name": d.Name, "ref": d.Ref, "text": d.Text})
	}
	return out
}

func rulesOf(s string) *qaskill.Record {
	if s == "" {
		return nil
	}
	var st storedRecord
	if json.Unmarshal([]byte(s), &st) != nil {
		return nil
	}
	r := st.Record
	r.By = st.By
	if r.Layers == nil {
		r.Layers = []qaskill.Layer{}
	}
	return &r
}
