package models

import "time"

// MRReview is one AI review of an MR at one head SHA (CR_QA_RFC P1). The
// review is written by a person's own agent over MCP (the server never
// calls an LLM); findings reach GitLab / GitHub only when a person approves
// and posts them with their own credentials. Unique per (link, iid, SHA).
type MRReview struct {
	ID              string  `gorm:"type:varchar(36);primaryKey" json:"id"`
	WorkspaceID     *string `gorm:"type:varchar(36);index" json:"workspaceId,omitempty"`
	LinkID          string  `gorm:"type:varchar(36);uniqueIndex:idx_mr_review_sha;not null" json:"linkId"`
	GitConnectionID string  `gorm:"type:varchar(36)" json:"gitConnectionId"`
	Provider        string  `gorm:"type:varchar(20)" json:"provider"`
	Project         string  `gorm:"type:varchar(500)" json:"project"`
	IID             int64   `gorm:"column:iid;uniqueIndex:idx_mr_review_sha;not null" json:"iid"`
	HeadSHA         string  `gorm:"type:varchar(64);uniqueIndex:idx_mr_review_sha;not null" json:"headSha"`
	Title           string  `gorm:"type:varchar(500)" json:"title"`
	WebURL          string  `gorm:"type:text" json:"webUrl"`
	// Kind: "" = a full review (P1), "round" = a round check (QA_MR_LOOP_RFC
	// Q1.b: verdicts on every open finding + a look at what changed since the
	// last check). One row per (link, iid, SHA) either way.
	Kind string `gorm:"type:varchar(10)" json:"kind,omitempty"`
	// BaseSHA: the MR's base commit when the row was claimed; a different
	// base later means a rebase, so the next round reads the whole diff.
	BaseSHA string `gorm:"type:varchar(64)" json:"baseSha,omitempty"`
	// Status: claimed | draft | posted | discarded | stale.
	Status    string `gorm:"type:varchar(20);index;not null" json:"status"`
	ClaimedBy string `gorm:"type:varchar(36);index" json:"claimedBy"`
	Agent     string `gorm:"type:varchar(60)" json:"agent"`
	Model     string `gorm:"type:varchar(100)" json:"model"`
	Summary   string `gorm:"type:text" json:"summary"`
	// FindingsJSON: []ReviewFinding.
	FindingsJSON string `gorm:"type:text" json:"-"`
	// RulesJSON: qaskill.Record — the rules the agent was given when it
	// claimed this check (QA_AGENT_RULES_PLAN Q1.d-1).
	RulesJSON string `gorm:"type:text" json:"-"`
	// MR people at context time (O3 approvers): author + reviewers usernames.
	AuthorUsername    string     `gorm:"type:varchar(200)" json:"authorUsername"`
	ReviewerUsernames string     `gorm:"type:text" json:"-"` // comma-separated
	SummaryNoteID     string     `gorm:"type:varchar(100)" json:"summaryNoteId,omitempty"`
	PostedAt          *time.Time `json:"postedAt,omitempty"`
	PostedBy          string     `gorm:"type:varchar(36)" json:"postedBy,omitempty"`
	// Clean: a person finished this review with nothing to fix (no approved
	// findings); Status is "posted" so every "review done" check counts it.
	Clean     bool      `json:"clean,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (r MRReview) QAOwner() (string, *string) { return r.ClaimedBy, r.WorkspaceID }

// ReviewFinding is one finding of an MRReview.
type ReviewFinding struct {
	ID         string `json:"id"`
	Severity   string `json:"severity"` // blocker | major | minor | nit
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Suggestion string `json:"suggestion,omitempty"`
	// Status: pending | approved | rejected | posted.
	Status    string `json:"status"`
	NoteID    string `json:"noteId,omitempty"`
	Inline    bool   `json:"inline,omitempty"` // posted on the diff line
	DecidedBy string `json:"decidedBy,omitempty"`
	PostError string `json:"postError,omitempty"`
	// Fix verification (P4.a): the latest verdict on a posted finding —
	// fixed | not_fixed | partly | obsolete — at commit VerifiedSHA.
	Verdict     string `json:"verdict,omitempty"`
	VerifiedSHA string `json:"verifiedSha,omitempty"`
	// Resolved: the GitLab thread was resolved from PatchMan (after a verified
	// fix, or by a person's own decision). ResolvedBy: that person's user id.
	Resolved   bool   `json:"resolved,omitempty"`
	ResolvedBy string `json:"resolvedBy,omitempty"`
	// CarriedFrom: an unposted finding of an earlier round judged not fixed,
	// copied into this round ("<reviewId>/<id>") so it can be decided and
	// posted at the current commit. CarriedTo: the copy, on the original.
	CarriedFrom string `json:"carriedFrom,omitempty"`
	CarriedTo   string `json:"carriedTo,omitempty"`
}

// FindingOpen: a posted finding still waiting for a fix to be verified.
func (f ReviewFinding) FindingOpen() bool {
	return f.Status == "posted" && !f.Resolved && f.Verdict != "fixed" && f.Verdict != "obsolete"
}

// MRReviewAudit records who sent which MR to which agent / model and who
// posted what (CR_QA_RFC expert panel: security).
type MRReviewAudit struct {
	ID       string    `gorm:"type:varchar(36);primaryKey" json:"id"`
	ReviewID string    `gorm:"type:varchar(36);index" json:"reviewId,omitempty"`
	UserID   string    `gorm:"type:varchar(36);index;not null" json:"userId"`
	LinkID   string    `gorm:"type:varchar(36);index" json:"linkId"`
	IID      int64     `gorm:"column:iid" json:"iid"`
	HeadSHA  string    `gorm:"type:varchar(64)" json:"headSha"`
	Action   string    `gorm:"type:varchar(30);not null" json:"action"` // context | claim | submit | decide | post
	Agent    string    `gorm:"type:varchar(60)" json:"agent,omitempty"`
	Model    string    `gorm:"type:varchar(100)" json:"model,omitempty"`
	Detail   string    `gorm:"type:text" json:"detail,omitempty"`
	At       time.Time `gorm:"index" json:"at"`
}

// MRVerification is one fix check (P4.a): a person's agent compares the
// posted findings of an MRReview with the changes since that review and
// gives a verdict per finding. Unique per (review, head SHA). Replies and
// thread resolution reach GitLab only on a person's click.
type MRVerification struct {
	ID          string  `gorm:"type:varchar(36);primaryKey" json:"id"`
	WorkspaceID *string `gorm:"type:varchar(36);index" json:"workspaceId,omitempty"`
	LinkID      string  `gorm:"type:varchar(36);index;not null" json:"linkId"`
	IID         int64   `gorm:"column:iid;not null" json:"iid"`
	ReviewID    string  `gorm:"type:varchar(36);uniqueIndex:idx_mr_verify_sha;not null" json:"reviewId"`
	FromSHA     string  `gorm:"type:varchar(64)" json:"fromSha"`
	HeadSHA     string  `gorm:"type:varchar(64);uniqueIndex:idx_mr_verify_sha;not null" json:"headSha"`
	// Status: claimed | submitted | applied.
	Status    string `gorm:"type:varchar(20);not null" json:"status"`
	ClaimedBy string `gorm:"type:varchar(36);index" json:"claimedBy"`
	Agent     string `gorm:"type:varchar(60)" json:"agent"`
	Model     string `gorm:"type:varchar(100)" json:"model"`
	Summary   string `gorm:"type:text" json:"summary"`
	// VerdictsJSON: []FindingVerdict.
	VerdictsJSON string `gorm:"type:text" json:"-"`
	// RulesJSON: qaskill.Record given at claim time.
	RulesJSON string `gorm:"type:text" json:"-"`
	// RecheckBy / RecheckAt: a person asked to run this check again at the
	// same commit (their agent's claim; the earlier verdicts stay until it
	// submits). Empty when no re-check is running.
	RecheckBy string     `gorm:"type:varchar(36)" json:"recheckBy,omitempty"`
	RecheckAt *time.Time `json:"recheckAt,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

func (v MRVerification) QAOwner() (string, *string) { return v.ClaimedBy, v.WorkspaceID }

// FindingVerdict is the agent's verdict on one finding.
type FindingVerdict struct {
	// FindingID as the fix check named it: the bare id for the check's own
	// review, "<reviewId>/<id>" for another review of the MR.
	FindingID string `json:"findingId"`
	// ReviewID: the review the finding belongs to ("" on checks made before
	// multi-review checks = the check's ReviewID).
	ReviewID string `json:"reviewId,omitempty"`
	Verdict  string `json:"verdict"` // fixed | not_fixed | partly | obsolete
	Evidence string `json:"evidence"`
	// Applied: resolved | replied | "" (what a person sent to GitLab).
	Applied    string `json:"applied,omitempty"`
	ApplyError string `json:"applyError,omitempty"`
	// PersonAction: resolve | reply when a person chose the action on this
	// row themselves (not the verdict's bulk button), whatever the verdict.
	PersonAction string `json:"personAction,omitempty"`
	// Previous: the verdict this row had before a re-check changed it.
	Previous string `json:"previous,omitempty"`
}

// QAMREvent is one thing that happened on an MR, for its round timeline
// (QA_MR_LOOP_RFC Q1.b): a check submitted, findings posted, verdicts
// applied, tests run, approved, merged, or (GitHub) a new head seen. The
// security record stays in MRReviewAudit.
type QAMREvent struct {
	ID          string  `gorm:"type:varchar(36);primaryKey" json:"id"`
	WorkspaceID *string `gorm:"type:varchar(36);index" json:"workspaceId,omitempty"`
	LinkID      string  `gorm:"type:varchar(36);index:idx_qa_mr_event_mr;uniqueIndex:idx_qa_mr_event_seen;not null" json:"linkId"`
	IID         int64   `gorm:"column:iid;index:idx_qa_mr_event_mr;uniqueIndex:idx_qa_mr_event_seen;not null" json:"iid"`
	SHA         string  `gorm:"type:varchar(64);uniqueIndex:idx_qa_mr_event_seen" json:"sha"`
	// Kind: round_checked | posted | verdicts_applied | tests_run | approved |
	// merged | round_seen.
	Kind string `gorm:"type:varchar(20);not null" json:"kind"`
	// SeenKey makes round_seen unique per (link, iid, SHA); "" (NULL-like
	// distinct values) for every other kind.
	SeenKey *string   `gorm:"type:varchar(12);uniqueIndex:idx_qa_mr_event_seen" json:"-"`
	UserID  string    `gorm:"type:varchar(36)" json:"userId,omitempty"`
	Agent   string    `gorm:"type:varchar(60)" json:"agent,omitempty"`
	Detail  string    `gorm:"type:text" json:"detail,omitempty"` // small JSON
	At      time.Time `gorm:"index:idx_qa_mr_event_mr" json:"at"`
}
