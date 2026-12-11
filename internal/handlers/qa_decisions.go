package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"patchman-be/internal/models"

	"github.com/gin-gonic/gin"
)

// A person's own decisions on posted findings (QA_FINDING_DECISIONS_PLAN,
// 2026-12-08). The fix check's buttons follow the agent's verdict; here a
// person resolves a thread or answers on it whatever the verdict (D1), and
// asks for the fix check to run again at the same commit (D2). Everything
// reaches GitLab / GitHub only on that person's click, under their own name.

type findingThreadInput struct {
	Action string `json:"action"` // resolve | reply
	Body   string `json:"body"`   // the reply; an optional note on resolve
	// VerificationID: the fix check the action was taken from; its row for
	// the finding is marked as sent, so the bulk buttons skip it.
	VerificationID string `json:"verificationId"`
}

// FindingThread — POST /api/qa/reviews/:id/findings/:fid/thread (D1).
func (h *QARadarHandler) FindingThread(c *gin.Context) {
	userID := c.GetString("userID")
	var r models.MRReview
	if !h.loadReview(c, userID, &r) {
		return
	}
	var in findingThreadInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body := strings.TrimSpace(in.Body)
	switch {
	case in.Action != "resolve" && in.Action != "reply":
		c.JSON(http.StatusBadRequest, gin.H{"error": "action must be resolve or reply"})
		return
	case in.Action == "reply" && body == "":
		c.JSON(http.StatusBadRequest, gin.H{"error": "Write the reply first"})
		return
	case utf8.RuneCountInString(body) > reviewFindingCap:
		c.JSON(http.StatusBadRequest, gin.H{"error": "The text is too long"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	lc, ok := h.linkAccess(ctx, c, userID, r.LinkID)
	if !ok {
		return
	}
	if !canApprove(&r, userID, lc.me) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only the MR's author, its reviewers or the review's owner can act on findings"})
		return
	}
	if !lc.ownIdentity(userID) {
		c.JSON(http.StatusForbidden, gin.H{"error": errNotYourIdentity})
		return
	}
	fs := reviewFindings(&r)
	idx := -1
	for i := range fs {
		if fs[i].ID == c.Param("fid") {
			idx = i
		}
	}
	if idx < 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Finding not found"})
		return
	}
	f := &fs[idx]
	if f.Status != "posted" {
		c.JSON(http.StatusConflict, gin.H{"error": "Only a finding posted on the MR has a thread"})
		return
	}
	if f.Resolved {
		c.JSON(http.StatusConflict, gin.H{"error": "This finding's thread is already resolved"})
		return
	}

	// From a fix check: same guard as its bulk buttons (one commit), and its
	// row for this finding must still be open.
	var v models.MRVerification
	var vs []models.FindingVerdict
	row := -1
	if in.VerificationID != "" {
		if !qaLoad(h.db, c, userID, in.VerificationID, &v, ViewerRole, "Verification not found") {
			return
		}
		if v.LinkID != r.LinkID || v.IID != r.IID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "That fix check is about another MR"})
			return
		}
		snap, err := lc.snapshot(ctx, r.IID, false)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		if snap.HeadSHA != v.HeadSHA {
			c.JSON(http.StatusConflict, gin.H{"error": "The MR got new commits since this fix check; run it again"})
			return
		}
		_ = json.Unmarshal([]byte(v.VerdictsJSON), &vs)
		for i := range vs {
			rid, fid := splitVerifyRef(v.ReviewID, vs[i].FindingID)
			if vs[i].ReviewID != "" {
				rid = vs[i].ReviewID
			}
			if rid == r.ID && fid == f.ID {
				row = i
			}
		}
		if row < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "That fix check has no verdict on this finding"})
			return
		}
		if vs[row].Applied != "" {
			c.JSON(http.StatusConflict, gin.H{"error": "This verdict was already sent"})
			return
		}
	}

	text := body
	if in.Action == "resolve" {
		text = "✅ Resolved by a person after review."
		if body != "" {
			text = "✅ Resolved: " + body
		}
	}
	if err := lc.replyThread(ctx, r.IID, f, text, in.Action == "resolve"); err != nil {
		msg, _ := capRunes(err.Error(), 300)
		c.JSON(http.StatusBadGateway, gin.H{"error": msg})
		return
	}
	// Re-read before writing: an agent's (re-)check may have saved new
	// verdicts while GitLab / GitHub answered.
	fid := f.ID
	if in.Action == "resolve" {
		var fresh models.MRReview
		if err := h.db.First(&fresh, "id = ?", r.ID).Error; err == nil {
			r = fresh
		}
		fs = reviewFindings(&r)
		for i := range fs {
			if fs[i].ID == fid {
				fs[i].Resolved, fs[i].ResolvedBy = true, userID
			}
		}
		setReviewFindings(&r, fs)
		if err := h.db.Save(&r).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Sent to the MR, but saving failed"})
			return
		}
	}
	out := gin.H{"review": reviewDTO(&r)}
	if row >= 0 {
		applied := "replied"
		if in.Action == "resolve" {
			applied = "resolved"
		}
		var fv models.MRVerification
		if err := h.db.First(&fv, "id = ?", v.ID).Error; err == nil {
			var cur []models.FindingVerdict
			_ = json.Unmarshal([]byte(fv.VerdictsJSON), &cur)
			for i := range cur {
				if cur[i].FindingID == vs[row].FindingID {
					cur[i].Applied, cur[i].PersonAction, cur[i].ApplyError = applied, in.Action, ""
				}
			}
			b, _ := json.Marshal(cur)
			fv.VerdictsJSON, fv.Status = string(b), "applied"
			h.db.Model(&fv).Updates(map[string]any{"verdicts_json": fv.VerdictsJSON, "status": fv.Status})
			out["verification"] = verificationDTO(&fv)
		}
	}
	if in.Action == "resolve" {
		h.endIdleRechecks(r.LinkID, r.IID)
	}
	invalidateQACaches(userID, r.WorkspaceID)
	h.audit(userID, &r, r.LinkID, r.IID, r.HeadSHA, "finding_"+in.Action, "", "", f.ID)
	recordMREvent(h.db, r.WorkspaceID, r.LinkID, r.IID, r.HeadSHA, "verdicts_applied", userID, "", gin.H{"sent": 1, "person": in.Action})
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// RerunVerification — POST /api/qa/verifications/:id/rerun (D2): run the
// fix check again at the same commit, e.g. after the author's replies. The
// caller's agent claims it with qa_verify_context; until it submits, the
// earlier verdicts stay and can still be applied. A new commit means a new
// round instead.
func (h *QARadarHandler) RerunVerification(c *gin.Context) {
	userID := c.GetString("userID")
	var v models.MRVerification
	if !qaLoad(h.db, c, userID, c.Param("id"), &v, ViewerRole, "Verification not found") {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	lc, ok := h.linkAccess(ctx, c, userID, v.LinkID)
	if !ok {
		return
	}
	vr := h.newVerifyReviews(v.LinkID, v.IID)
	r, _ := vr.finding(v.ReviewID, "")
	if r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "The review is gone"})
		return
	}
	if !canApprove(r, userID, lc.me) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only the MR's author, its reviewers or the review's owner can re-check"})
		return
	}
	switch {
	case v.Status == "claimed":
		c.JSON(http.StatusConflict, gin.H{"error": "This fix check is still running"})
		return
	case h.recheckFresh(&v) && v.RecheckBy != userID:
		c.JSON(http.StatusConflict, gin.H{"error": "Another person's agent is re-checking this commit"})
		return
	}
	snap, err := lc.snapshot(ctx, v.IID, false)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if snap.HeadSHA != v.HeadSHA {
		c.JSON(http.StatusConflict, gin.H{"error": "The MR got new commits since this fix check; check the new round instead"})
		return
	}
	if len(h.verifySources(v.LinkID, v.IID, v.HeadSHA)) == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "Nothing left to re-check: every finding is fixed or resolved"})
		return
	}
	now := h.now()
	v.RecheckBy, v.RecheckAt = userID, &now
	if err := h.db.Model(&v).Updates(map[string]any{"recheck_by": userID, "recheck_at": now}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start the re-check"})
		return
	}
	invalidateQACaches(userID, v.WorkspaceID)
	h.audit(userID, r, v.LinkID, v.IID, v.HeadSHA, "verify_rerun", noteAgent(c), "", "")
	c.JSON(http.StatusOK, gin.H{"data": verificationDTO(&v)})
}

// endIdleRechecks drops a re-check that has nothing left to judge (a person
// resolved the last open finding meanwhile): its agent gets "nothing to
// verify" and would never submit, so the Hub would show it running.
func (h *QARadarHandler) endIdleRechecks(linkID string, iid int64) {
	var rows []models.MRVerification
	h.db.Where("link_id = ? AND iid = ? AND recheck_by <> ''", linkID, iid).Find(&rows)
	for i := range rows {
		if len(h.verifySources(linkID, iid, rows[i].HeadSHA)) == 0 {
			h.db.Model(&rows[i]).Updates(map[string]any{"recheck_by": "", "recheck_at": nil})
		}
	}
}
