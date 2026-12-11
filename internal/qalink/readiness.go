package qalink

// "Hazır mı?" and "Top kimde?" (QA_MR_LOOP_RFC §6.2–6.3, Q1.b plan §4.3):
// one pure function so the Radar, the board, the MR page and MCP all agree.
// Unknown facts are gray ("not measured"), never red.

// Readiness item states.
const (
	StateGreen = "green"
	StateRed   = "red"
	StateGray  = "gray"
)

// Overall readiness.
const (
	ReadyGreen  = "green"  // nothing red, nothing gray
	ReadyYellow = "yellow" // nothing red, something not measured
	ReadyRed    = "red"
)

// Ball: whose turn it is.
const (
	BallDraft    = "draft"
	BallAuthor   = "author"
	BallReviewer = "reviewer"
	BallTests    = "tests"
	BallReady    = "ready"
)

// AI badge (not a state: it never holds the ball).
const (
	AIWaiting  = "waiting"
	AIChecking = "checking"
	AIDone     = "done"
)

// ReadinessIn is what the server knows about one open MR at its head commit.
type ReadinessIn struct {
	Draft             bool
	Pipeline          *string // nil = no pipeline / unknown
	HasConflicts      bool
	NeedsRebase       bool
	UnresolvedThreads *bool
	// ThreadsAnswered: the MR author wrote the newest note on every
	// unresolved thread (known only for MRs with open posted findings).
	ThreadsAnswered bool
	// Approvals: nil = unknown (the approvals call failed / not available).
	NonAuthorApprovals *int

	// The check at head: "" none, "claimed" (in progress), "done".
	Check string

	// Findings (blocker/major only, except NotFixed which counts any severity).
	NotFixed         int // judged not_fixed / partly at head (posted or carried)
	PostedAtHead     int // posted at head and still open
	PendingAtHead    int // at head, no decision yet (pending)
	ApprovedUnposted int // at head, approved but not posted
	UnjudgedOld      int // open findings of earlier rounds with no verdict at head
	// AuthorAnswered: of NotFixed + PostedAtHead, the findings whose thread
	// the author answered last — the reviewer's move, not the author's.
	AuthorAnswered int

	// Tests linked to the MR / its Jira issue (active cases only).
	TestsExecutable int // active cases with runnable steps
	TestsManual     int // active manual-only cases (run by an agent in Q3)
	TestsRanAtHead  int // executable cases in the latest run at head
	TestsFailedHead int // of those, failed / errored
}

// ReadinessItem is one row of "Hazır mı?". Code is a stable reason code the
// UI translates; N / M carry counts for it.
type ReadinessItem struct {
	Key   string `json:"key"` // ai | findings | ac | tests | pipeline | merge | approval
	State string `json:"state"`
	Code  string `json:"code"`
	N     int    `json:"n,omitempty"`
	M     int    `json:"m,omitempty"`
}

// Readiness is the result for one MR.
type Readiness struct {
	Status string          `json:"status"`
	Ball   string          `json:"ball"`
	AI     string          `json:"ai"`
	Items  []ReadinessItem `json:"items"`
}

// ComputeReadiness evaluates the checklist and whose turn it is.
func ComputeReadiness(in ReadinessIn) Readiness {
	items := make([]ReadinessItem, 0, 7)
	add := func(key, state, code string, n, m int) {
		items = append(items, ReadinessItem{Key: key, State: state, Code: code, N: n, M: m})
	}

	ai := AIWaiting
	switch in.Check {
	case "done":
		ai = AIDone
		add("ai", StateGreen, "checked", 0, 0)
	case "claimed":
		ai = AIChecking
		add("ai", StateGray, "checking", 0, 0)
	default:
		add("ai", StateGray, "notChecked", 0, 0)
	}

	openN := in.NotFixed + in.PostedAtHead + in.PendingAtHead + in.ApprovedUnposted + in.UnjudgedOld
	switch {
	case in.NotFixed > 0:
		add("findings", StateRed, "notFixed", in.NotFixed, openN)
	case in.PostedAtHead > 0:
		add("findings", StateRed, "posted", in.PostedAtHead, openN)
	case in.PendingAtHead+in.ApprovedUnposted > 0:
		add("findings", StateRed, "undecided", in.PendingAtHead+in.ApprovedUnposted, openN)
	case in.UnjudgedOld > 0:
		add("findings", StateRed, "unjudged", in.UnjudgedOld, openN)
	default:
		add("findings", StateGreen, "none", 0, 0)
	}

	add("ac", StateGray, "laterPhase", 0, 0)

	switch {
	case in.TestsFailedHead > 0:
		add("tests", StateRed, "failed", in.TestsFailedHead, in.TestsExecutable)
	case in.TestsExecutable == 0 && in.TestsManual > 0:
		add("tests", StateGray, "manualOnly", in.TestsManual, 0)
	case in.TestsExecutable == 0:
		add("tests", StateGray, "none", 0, 0)
	case in.TestsRanAtHead < in.TestsExecutable:
		add("tests", StateGray, "notAllRan", in.TestsRanAtHead, in.TestsExecutable)
	default:
		add("tests", StateGreen, "passed", in.TestsExecutable, in.TestsManual)
	}

	p := ""
	if in.Pipeline != nil {
		p = *in.Pipeline
	}
	switch p {
	case "success":
		add("pipeline", StateGreen, "success", 0, 0)
	case "failed", "canceled", "cancelled", "failure", "error", "timed_out":
		add("pipeline", StateRed, "failed", 0, 0)
	case "":
		add("pipeline", StateGray, "none", 0, 0)
	default:
		add("pipeline", StateGray, "running", 0, 0)
	}

	switch {
	case in.HasConflicts:
		add("merge", StateRed, "conflict", 0, 0)
	case in.NeedsRebase:
		add("merge", StateRed, "rebase", 0, 0)
	case in.UnresolvedThreads != nil && *in.UnresolvedThreads:
		add("merge", StateRed, "threads", 0, 0)
	case in.UnresolvedThreads == nil:
		add("merge", StateGray, "unknown", 0, 0)
	default:
		add("merge", StateGreen, "clear", 0, 0)
	}

	switch {
	case in.NonAuthorApprovals == nil:
		add("approval", StateGray, "unknown", 0, 0)
	case *in.NonAuthorApprovals > 0:
		add("approval", StateGreen, "approved", *in.NonAuthorApprovals, 0)
	default:
		add("approval", StateRed, "missing", 0, 0)
	}

	status := ReadyGreen
	for _, it := range items {
		if it.State == StateRed {
			status = ReadyRed
			break
		}
		if it.State == StateGray {
			status = ReadyYellow
		}
	}

	failedPipeline := p == "failed" || p == "canceled" || p == "cancelled" || p == "failure" || p == "error" || p == "timed_out"
	unresolved := in.UnresolvedThreads != nil && *in.UnresolvedThreads
	// Threads and findings the author already answered wait on the reviewer.
	authorFindings := in.NotFixed+in.PostedAtHead > in.AuthorAnswered
	answered := in.AuthorAnswered > 0 || (unresolved && in.ThreadsAnswered)
	ball := BallReady
	switch {
	case in.Draft:
		ball = BallDraft
	case failedPipeline || in.HasConflicts || in.NeedsRebase || (unresolved && !in.ThreadsAnswered) || authorFindings || in.TestsFailedHead > 0:
		ball = BallAuthor
	case answered || in.PendingAtHead > 0 || in.ApprovedUnposted > 0 || in.UnjudgedOld > 0 || in.NonAuthorApprovals == nil || *in.NonAuthorApprovals == 0:
		ball = BallReviewer
	case in.TestsExecutable > 0 && in.TestsRanAtHead < in.TestsExecutable:
		ball = BallTests
	case status == ReadyRed:
		// Anything red not covered above stays with the reviewer.
		ball = BallReviewer
	}
	return Readiness{Status: status, Ball: ball, AI: ai, Items: items}
}
