package mcp

import (
	"strings"
	"testing"
)

func TestCompactQARadarSaysWhatIsCut(t *testing.T) {
	body := `{"data":{"generatedAt":"t","links":[
{"gitProject":"grp/api","status":"ok","shown":300,"total":412,"truncated":true},
{"gitProject":"o/r","status":"noAccess","error":"You can't use this link's Git connection","shown":0,"total":null}],
"mrs":[{"ref":"mr:l1:1","project":"grp/api","provider":"gitlab","iid":1,"title":"MER-1 x","state":"opened","author":{"username":"ada"},
"reviewers":[{"username":"bo"}],"approvedBy":["bo"],"pipeline":"failed","jiraKey":"MER-1","jira":{"status":"Done"},
"signals":[{"kind":"stuck","reason":"pipeline"},{"kind":"aiAssisted","reason":"trailer"}]}],"merged":[]}}`
	out := compactQARadar(body, "", true)
	for _, want := range []string{"300 of 412 open MRs", "TRUNCATED", "noAccess", "grp/api!1", "bo✓", "MER-1 Done", "stuck(pipeline)", "possibly AI-assisted"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if f := compactQARadar(body, "noJira", true); !strings.Contains(f, "0 of 1 open MRs have signal noJira") {
		t.Errorf("filter: %s", f)
	}
	if hidden := compactQARadar(body, "", false); strings.Contains(hidden, "MER-1 Done") || !strings.Contains(hidden, "Jira details hidden") {
		t.Errorf("jira leaked without the jira group:\n%s", hidden)
	}
}

func TestQARadarSignalFilterKnowsEverySignal(t *testing.T) {
	for _, ok := range []string{"", "unverifiedFixes", "stuck", "aiAssisted"} {
		if e := qaRadarSignalError(ok); e != "" {
			t.Errorf("%q refused: %s", ok, e)
		}
	}
	if e := qaRadarSignalError("unverified"); !strings.Contains(e, "unknown signal") || !strings.Contains(e, "unverifiedFixes") {
		t.Errorf("typo: %s", e)
	}
}

func TestCompactRoundContext(t *testing.T) {
	body := `{"data":{"link":{"id":"l1","project":"grp/app","provider":"gitlab"},
"mr":{"iid":1,"title":"MER-1 x","author":"bo","targetBranch":"main","headSha":"h2aaaaaaaa","webUrl":"u"},
"round":{"first":false,"headSha":"h2aaaaaaaa","sinceSha":"h1bbbbbbbb","fullDiff":false},
"open":[{"findingId":"r1/2","severity":"major","file":"a.go","line":3,"title":"no timeout","body":"add one","raisedAt":"h1bbbbbbbb","posted":false}],
"files":[{"path":"a.go","status":"modified","diff":"+DELTA"}],"omittedFiles":[],
"claim":{"claimed":true,"roundId":"r2"},"guidance":"judge every open finding"}}`
	out := compactRoundContext(body, true)
	for _, want := range []string{"only what changed since the last check at h1bbbbbb", "roundId=r2", "findingId=r1/2", "not posted yet", "+DELTA", "judge every open finding"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Earlier findings are untrusted text too: they come after the marker.
	if strings.Index(out, "findingId=r1/2") < strings.Index(out, untrustedBegin) {
		t.Errorf("open findings outside the untrusted block:\n%s", out)
	}
}
