package models

import "time"

// QAProjectLink ties a Git project to a Jira project for the CR + QA Hub
// (CR_QA_P0_PLAN P0.b): MRs of the project are matched to issues of the Jira
// project by key (internal/qalink). Personal (WorkspaceID nil) or shared with
// a workspace, like the other QA rows.
type QAProjectLink struct {
	ID               string  `gorm:"type:varchar(36);primaryKey" json:"id"`
	UserID           string  `gorm:"type:varchar(36);index;not null" json:"userId"`
	WorkspaceID      *string `gorm:"type:varchar(36);index" json:"workspaceId,omitempty"`
	GitConnectionID  string  `gorm:"type:varchar(36);not null" json:"gitConnectionId"`
	GitProject       string  `gorm:"type:varchar(500);not null" json:"gitProject"` // GitLab id / group/repo, GitHub owner/name
	JiraConnectionID string  `gorm:"type:varchar(36)" json:"jiraConnectionId"`
	JiraProjectKey   string  `gorm:"type:varchar(50)" json:"jiraProjectKey"`
	KeyPattern       string  `gorm:"type:varchar(200)" json:"keyPattern"` // "" = PROJECT-123
	TestEnvironment  string  `gorm:"type:varchar(36)" json:"testEnvironmentId"`
	// RepoRules: read review rules and conventions from the repository's
	// target branch for the AI (QA_AGENT_RULES_PLAN Q1.d-2); nil = on.
	RepoRules *bool `json:"repoRules"`
	// GitLab webhook secret (SHA-256 hex); the secret itself is shown once.
	WebhookSecretHash string     `gorm:"type:varchar(64)" json:"-"`
	WebhookAt         *time.Time `json:"webhookAt,omitempty"` // last event received
	HasWebhook        bool       `gorm:"-" json:"hasWebhook"`
	// The caller's own connections for this link (QALinkConnectionMap),
	// filled on list; not stored here.
	MyGitConnectionID  string    `gorm:"-" json:"myGitConnectionId,omitempty"`
	MyJiraConnectionID string    `gorm:"-" json:"myJiraConnectionId,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// QAOwner: who owns the link and which workspace shares it.
func (l QAProjectLink) QAOwner() (string, *string) { return l.UserID, l.WorkspaceID }

// QASettings are the MR Radar thresholds of one QA space (CR_QA_P0_PLAN
// P0.c): a workspace, or a user's personal space (WorkspaceID nil). Zero /
// empty values turn their signal off (O6). No gorm defaults: a zero must
// stay zero.
type QASettings struct {
	ID              string  `gorm:"type:varchar(36);primaryKey" json:"id"`
	UserID          string  `gorm:"type:varchar(36);index;not null" json:"userId"`
	WorkspaceID     *string `gorm:"type:varchar(36);index" json:"workspaceId,omitempty"`
	SLAHours        int     `json:"slaHours"`
	LargeFiles      int     `json:"largeFiles"`
	SourcePatterns  string  `gorm:"type:text" json:"sourcePatterns"`
	TestPatterns    string  `gorm:"type:text" json:"testPatterns"`
	DisabledSignals string  `gorm:"type:varchar(500)" json:"disabledSignals"` // comma-separated kinds
	TestStatuses    string  `gorm:"type:varchar(500)" json:"testStatuses"`    // Jira status names, comma-separated
	MergedDays      int     `json:"mergedDays"`                               // look-back for merged MRs (0 = 7)
	DigestHour      *int    `json:"digestHour"`
	// ReviewGuide: the team's review rules (conventions, risky areas,
	// severity policy), given to every AI review / fix check (P4.a).
	ReviewGuide string `gorm:"type:text" json:"reviewGuide"`
	// GuideUpdatedBy: who saved ReviewGuide last (a check its own runner's
	// rules shaped is shown on the round, QA_AGENT_RULES_PLAN K7).
	GuideUpdatedBy string `gorm:"type:varchar(36)" json:"guideUpdatedBy,omitempty"`
	// Timezone of DigestHour (IANA); "" = UTC.
	Timezone string `gorm:"type:varchar(64)" json:"timezone"`
	// DigestSentDay: the local day the channel digest last went out.
	DigestSentDay string    `gorm:"type:varchar(10)" json:"-"` // local hour 0–23, nil = off
	UpdatedAt     time.Time `json:"updatedAt"`
}

func (s QASettings) QAOwner() (string, *string) { return s.UserID, s.WorkspaceID }

// QAInboxSnooze hides one Inbox item for a user until a time.
type QAInboxSnooze struct {
	ID        string    `gorm:"type:varchar(36);primaryKey" json:"id"`
	UserID    string    `gorm:"type:varchar(36);uniqueIndex:idx_qa_snooze_user_ref;not null" json:"userId"`
	ItemRef   string    `gorm:"type:varchar(300);uniqueIndex:idx_qa_snooze_user_ref;not null" json:"itemRef"`
	Until     time.Time `json:"until"`
	CreatedAt time.Time `json:"createdAt"`
}

// QALinkConnectionMap lets one person read a shared QA link through their
// own Git / Jira connection instead of the link's (CR_QA_P0_PLAN P0.c):
// with their own token the radar knows who "me" is, so their reviews,
// stuck MRs and Jira test queue reach their Inbox. Empty field = the
// link's connection.
type QALinkConnectionMap struct {
	ID               string    `gorm:"type:varchar(36);primaryKey" json:"id"`
	LinkID           string    `gorm:"type:varchar(36);uniqueIndex:idx_qa_link_map;not null" json:"linkId"`
	UserID           string    `gorm:"type:varchar(36);uniqueIndex:idx_qa_link_map;not null" json:"userId"`
	GitConnectionID  string    `gorm:"type:varchar(36)" json:"gitConnectionId"`
	JiraConnectionID string    `gorm:"type:varchar(36)" json:"jiraConnectionId"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// QAUserRules: one person's own rules for their CR + QA agent
// (QA_AGENT_RULES_PLAN Q1.d-1). They apply only to checks that person's agent
// runs, may add checks but never remove one, and are stored on each check so
// the team can read them.
type QAUserRules struct {
	UserID string `gorm:"type:varchar(36);primaryKey" json:"userId"`
	Body   string `gorm:"type:text" json:"body"`
	// ExtraTools: comma-separated tool names allowed on top of the CR + QA
	// ones when the person starts the agent by hand (never the night run).
	ExtraTools string    `gorm:"type:text" json:"-"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// QARule is a team rule or skill of a QA space (QA_AGENT_RULES_PLAN
// Q1.d-2): given to every CR + QA agent of the space's MRs — always (a rule
// without paths), when a changed file matches AppliesTo / the MR's Jira
// project is in JiraProjects, or, for a skill that doesn't match, listed by
// name and description only. LinkID "" = every link of the space.
type QARule struct {
	ID          string  `gorm:"type:varchar(36);primaryKey" json:"id"`
	UserID      string  `gorm:"type:varchar(36);index;not null" json:"userId"`
	WorkspaceID *string `gorm:"type:varchar(36);index" json:"workspaceId,omitempty"`
	LinkID      string  `gorm:"type:varchar(36);index" json:"linkId"`
	Kind        string  `gorm:"type:varchar(10);not null" json:"kind"` // rule | skill
	Name        string  `gorm:"type:varchar(120);not null" json:"name"`
	Description string  `gorm:"type:varchar(500)" json:"description"`
	Body        string  `gorm:"type:text" json:"body"`
	// AppliesTo: globs, comma / newline separated ("" = no path filter).
	AppliesTo    string    `gorm:"type:text" json:"appliesTo"`
	JiraProjects string    `gorm:"type:varchar(500)" json:"jiraProjects"` // comma-separated keys
	Enabled      bool      `json:"enabled"`
	Version      int       `json:"version"`
	UpdatedBy    string    `gorm:"type:varchar(36)" json:"updatedBy"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

func (r QARule) QAOwner() (string, *string) { return r.UserID, r.WorkspaceID }
