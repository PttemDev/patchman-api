package qalink

import "testing"

func TestComputeReadiness(t *testing.T) {
	sp := func(s string) *string { return &s }
	ip := func(n int) *int { return &n }
	bp := func(b bool) *bool { return &b }
	ok := ReadinessIn{Pipeline: sp("success"), UnresolvedThreads: bp(false), NonAuthorApprovals: ip(1), Check: "done", TestsExecutable: 2, TestsRanAtHead: 2}
	item := func(r Readiness, key string) ReadinessItem {
		for _, it := range r.Items {
			if it.Key == key {
				return it
			}
		}
		t.Fatalf("no item %s", key)
		return ReadinessItem{}
	}
	cases := []struct {
		name         string
		mod          func(*ReadinessIn)
		status, ball string
		key, state   string
	}{
		// AC is always gray before Q3, so the best an MR can be is yellow.
		{"all known good", func(*ReadinessIn) {}, ReadyYellow, BallReady, "ac", StateGray},
		{"draft", func(in *ReadinessIn) { in.Draft = true }, ReadyYellow, BallDraft, "ai", StateGreen},
		{"not fixed", func(in *ReadinessIn) { in.NotFixed = 1 }, ReadyRed, BallAuthor, "findings", StateRed},
		{"posted at head", func(in *ReadinessIn) { in.PostedAtHead = 1 }, ReadyRed, BallAuthor, "findings", StateRed},
		{"undecided", func(in *ReadinessIn) { in.PendingAtHead = 2 }, ReadyRed, BallReviewer, "findings", StateRed},
		{"approved not posted", func(in *ReadinessIn) { in.ApprovedUnposted = 1 }, ReadyRed, BallReviewer, "findings", StateRed},
		{"unjudged old", func(in *ReadinessIn) { in.Check = ""; in.UnjudgedOld = 1 }, ReadyRed, BallReviewer, "ai", StateGray},
		{"approvals unknown", func(in *ReadinessIn) { in.NonAuthorApprovals = nil }, ReadyYellow, BallReviewer, "approval", StateGray},
		{"no approval", func(in *ReadinessIn) { in.NonAuthorApprovals = ip(0) }, ReadyRed, BallReviewer, "approval", StateRed},
		{"pipeline failed", func(in *ReadinessIn) { in.Pipeline = sp("failed") }, ReadyRed, BallAuthor, "pipeline", StateRed},
		{"pipeline running", func(in *ReadinessIn) { in.Pipeline = sp("running") }, ReadyYellow, BallReady, "pipeline", StateGray},
		{"conflict", func(in *ReadinessIn) { in.HasConflicts = true }, ReadyRed, BallAuthor, "merge", StateRed},
		{"rebase", func(in *ReadinessIn) { in.NeedsRebase = true }, ReadyRed, BallAuthor, "merge", StateRed},
		{"threads", func(in *ReadinessIn) { in.UnresolvedThreads = bp(true) }, ReadyRed, BallAuthor, "merge", StateRed},
		{"threads unknown", func(in *ReadinessIn) { in.UnresolvedThreads = nil }, ReadyYellow, BallReady, "merge", StateGray},
		// D4: the author answered last — the reviewer's move; the checklist stays red.
		{"threads answered", func(in *ReadinessIn) { in.UnresolvedThreads, in.ThreadsAnswered = bp(true), true }, ReadyRed, BallReviewer, "merge", StateRed},
		{"not fixed, answered", func(in *ReadinessIn) {
			in.UnresolvedThreads, in.ThreadsAnswered, in.NotFixed, in.AuthorAnswered = bp(true), true, 1, 1
		}, ReadyRed, BallReviewer, "findings", StateRed},
		{"one of two answered", func(in *ReadinessIn) {
			in.UnresolvedThreads, in.NotFixed, in.PostedAtHead, in.AuthorAnswered = bp(true), 1, 1, 1
		}, ReadyRed, BallAuthor, "findings", StateRed},
		{"answered, other thread open", func(in *ReadinessIn) {
			in.UnresolvedThreads, in.NotFixed, in.AuthorAnswered = bp(true), 1, 1
		}, ReadyRed, BallAuthor, "merge", StateRed},
		{"answered but conflict", func(in *ReadinessIn) {
			in.UnresolvedThreads, in.ThreadsAnswered, in.HasConflicts = bp(true), true, true
		}, ReadyRed, BallAuthor, "merge", StateRed},
		{"tests failed", func(in *ReadinessIn) { in.TestsFailedHead = 1 }, ReadyRed, BallAuthor, "tests", StateRed},
		{"tests partly ran", func(in *ReadinessIn) { in.TestsRanAtHead = 1 }, ReadyYellow, BallTests, "tests", StateGray},
		{"no tests", func(in *ReadinessIn) { in.TestsExecutable, in.TestsRanAtHead = 0, 0 }, ReadyYellow, BallReady, "tests", StateGray},
		{"manual only", func(in *ReadinessIn) { in.TestsExecutable, in.TestsRanAtHead, in.TestsManual = 0, 0, 3 }, ReadyYellow, BallReady, "tests", StateGray},
		{"checking", func(in *ReadinessIn) { in.Check = "claimed" }, ReadyYellow, BallReady, "ai", StateGray},
	}
	for _, tc := range cases {
		in := ok
		tc.mod(&in)
		r := ComputeReadiness(in)
		if r.Status != tc.status || r.Ball != tc.ball || item(r, tc.key).State != tc.state {
			t.Errorf("%s: status=%s ball=%s %s=%s; want %s %s %s", tc.name, r.Status, r.Ball, tc.key, item(r, tc.key).State, tc.status, tc.ball, tc.state)
		}
	}
	if r := ComputeReadiness(ok); r.AI != AIDone || len(r.Items) != 7 {
		t.Fatalf("ai/items: %+v", r)
	}
	if r := ComputeReadiness(ReadinessIn{}); r.AI != AIWaiting {
		t.Fatalf("no check: %s", r.AI)
	}
}
