package publish

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinalIssueBodyByteBoundary(t *testing.T) {
	for _, extra := range []int{0, 1} {
		d := draft
		d.ReportID, d.Body = "boundary", ""
		overhead := len(issueBody(d))
		d.Body = strings.Repeat("é", (60*1024-overhead)/2)
		d.Body += strings.Repeat("x", 60*1024-len(issueBody(d))+extra)
		f := newFake()
		_, err := Submit(context.Background(), f.exec, t.TempDir(), d)
		if extra == 0 {
			if err != nil || f.in(create) != issueBody(d) || len(f.in(create)) != 60*1024 {
				t.Fatalf("exact limit: %v, sent %d bytes", err, len(f.in(create)))
			}
		} else if err == nil || !strings.Contains(err.Error(), "Review") || len(f.calls) != 0 {
			t.Fatalf("oversize must fail before remote work: %v %v", err, f.calls)
		}
	}
}

func TestFinalCommentBodyByteBoundary(t *testing.T) {
	for _, mode := range []Mode{Confirm, Update} {
		for _, extra := range []int{0, 1} {
			d := draft
			d.ReportID, d.Mode, d.IssueRef, d.Body = "boundary", mode, "3", ""
			d.Body = strings.Repeat("x", 60*1024-len(commentBody(d, ""))+extra)
			f := newFake()
			f.out["api issues"] = "me\n" // the signed-in account opened the issue
			_, err := Submit(context.Background(), f.exec, t.TempDir(), d)
			if extra == 0 {
				if err != nil || f.in("issue comment") != commentBody(d, "https://gist.github.com/abc") {
					t.Fatalf("mode %d, exact limit: %v", mode, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "Review") || len(f.calls) != 0 {
				t.Fatalf("mode %d: oversize must fail before the public gist: %v %v", mode, err, f.calls)
			}
		}
	}
}

func TestAccountSwitchKeepsUncertainRecovery(t *testing.T) {
	for _, gist := range []bool{false, true} {
		f, dir := newFake(), t.TempDir()
		d := draft
		d.ReportID = "account-recovery"
		if gist {
			f.fail["gist create"] = true
		} else {
			f.fail["issue create"] = true
		}
		if _, err := Submit(context.Background(), f.exec, dir, d); err == nil {
			t.Fatal("expected uncertain write")
		}
		s, err := load(filepath.Join(dir, d.ReportID, "state.json"))
		if err != nil || s.Account != "me" || s.Stage != Uncertain {
			t.Fatalf("account not bound before write: %+v %v", s, err)
		}
		f.calls = nil
		f.out["api user"] = "other"
		if _, err := Resume(context.Background(), f.exec, dir, d.ReportID); err == nil || !strings.Contains(err.Error(), "gh auth login") {
			t.Fatalf("expected actionable account mismatch: %v", err)
		}
		if len(f.calls) != 2 || f.count("auth status") != 1 || f.count("api user") != 1 {
			t.Fatal("mismatch did remote work", f.calls)
		}
		f.calls = nil
		f.out["api user"] = "me"
		f.fail["issue create"], f.fail["gist create"] = false, false
		if gist {
			f.out["api gists"] = "https://gist.github.com/recovered"
		} else {
			f.out["api issues"] = "https://github.com/projectbluefin/dakota/issues/9"
			f.out["issue view"] = "kind/bug"
		}
		if _, err := Resume(context.Background(), f.exec, dir, d.ReportID); err != nil {
			t.Fatal(err)
		}
		wantGists := 1
		if gist {
			wantGists = 0
		}
		if f.count(create) != 0 || f.count("gist create") != wantGists || f.count("issue artifact") != 0 {
			t.Fatal("recovery duplicated an accepted write", f.calls)
		}
		s, err = load(filepath.Join(dir, d.ReportID, "state.json"))
		if err != nil || s.ReportID != d.ReportID || s.Account != "me" || s.Stage != Published {
			t.Fatalf("lost recovery identity: %+v %v", s, err)
		}
	}
}

func TestOversizedResumeRefusedBeforeRemoteWork(t *testing.T) {
	f, dir := newFake(), t.TempDir()
	d := draft
	d.ReportID, d.Body = "oversized-resume", strings.Repeat("x", 60*1024)
	if err := save(dir, &Saved{ReportID: d.ReportID, Stage: Reviewed, Draft: d}); err != nil {
		t.Fatal(err)
	}
	if _, err := Resume(context.Background(), f.exec, dir, d.ReportID); err == nil || !strings.Contains(err.Error(), "Review") {
		t.Fatalf("oversized resume accepted: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatal("oversized resume caused remote work", f.calls)
	}
}

func TestEmptyAuthenticatedAccountRefused(t *testing.T) {
	f := newFake()
	f.out["api user"] = "\n"
	if _, err := Submit(context.Background(), f.exec, t.TempDir(), draft); !errors.Is(err, ErrNotSignedIn) {
		t.Fatalf("empty identity accepted: %v", err)
	}
	if f.count(create) != 0 {
		t.Fatal("wrote without an account")
	}
}

func TestUpdateResumeGistAndComment(t *testing.T) {
	if NewIssue != 0 || Confirm != 1 || Update != 2 {
		t.Fatal("saved mode values changed")
	}
	f, dir := newFake(), t.TempDir()
	d := draft
	d.Mode, d.IssueRef, d.ReportID = Update, "#3", "update-report"
	f.out["api issues"] = "ME\n" // the signed-in account opened the issue
	f.fail["gist create"] = true
	if _, err := Submit(context.Background(), f.exec, dir, d); err == nil {
		t.Fatal("expected interrupted gist upload")
	}
	f.fail["gist create"] = false
	f.out["api gists"] = "https://gist.github.com/abc\n"
	f.fail["issue comment"] = true
	if _, err := Resume(context.Background(), f.exec, dir, d.ReportID); err == nil {
		t.Fatal("expected interrupted comment")
	}
	body := f.in("issue comment")
	if !strings.Contains(body, "<!-- bluefin-report-update -->") || strings.Contains(body, "bluefin-report-confirm") || !strings.Contains(body, "Full report: https://gist.github.com/abc") {
		t.Fatal(body)
	}
	f.fail["issue comment"] = false
	f.out["api comments"] = "123"
	if _, err := Resume(context.Background(), f.exec, dir, d.ReportID); err != nil {
		t.Fatal(err)
	}
	if f.count(create) != 0 || f.count("gist create") != 1 || f.count("issue artifact") != 0 || f.count("issue comment") != 1 {
		t.Fatal("update duplicated writes", f.calls)
	}
	if p, err := Pending(dir); err != nil || len(p) != 0 {
		t.Fatal(p, err)
	}
}

func TestUpdateRefusedForOtherReporter(t *testing.T) {
	f, dir := newFake(), t.TempDir()
	f.out["api issues"] = "someone-else\n"
	d := draft
	d.Mode, d.IssueRef, d.ReportID = Update, "3", "foreign-update"
	if _, err := Submit(context.Background(), f.exec, dir, d); err == nil || !strings.Contains(err.Error(), "Confirm Existing Issue") {
		t.Fatalf("update on another reporter's issue accepted: %v", err)
	}
	if f.count("issue") != 0 {
		t.Fatal("wrote to another reporter's issue", f.calls)
	}
	if p, err := Pending(dir); err != nil || len(p) != 0 {
		t.Fatal("refused update left a draft", p, err)
	}
}

func TestUnknownPublishModeRefused(t *testing.T) {
	f, dir := newFake(), t.TempDir()
	d := draft
	d.Mode, d.ReportID = Mode(3), "unknown"
	if _, err := Submit(context.Background(), f.exec, dir, d); err == nil {
		t.Fatal("unknown mode submitted")
	}
	if err := save(dir, &Saved{ReportID: d.ReportID, Stage: Reviewed, Draft: d}); err != nil {
		t.Fatal(err)
	}
	if _, err := Resume(context.Background(), f.exec, dir, d.ReportID); err == nil {
		t.Fatal("unknown mode resumed")
	}
	if len(f.calls) != 0 {
		t.Fatal("unknown mode caused remote work", f.calls)
	}
}

func TestNeverUsesArtifacts(t *testing.T) {
	f, dir := newFake(), t.TempDir()
	d := draft
	d.ReportID = NewReportID()
	r, err := Submit(context.Background(), f.exec, dir, d)
	if err != nil || r.IssueURL == "" || r.GistURL != "https://gist.github.com/abc" {
		t.Fatalf("err=%v r=%+v", err, r)
	}
	if p, err := Pending(dir); err != nil || len(p) != 0 {
		t.Fatalf("pending=%v err=%v", p, err)
	}
	if f.count("issue artifact") != 0 || f.count("gist create --public") != 1 || f.count("issue comment") != 1 {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

// A draft from an older version can hold a comment over today's limit that GitHub already accepted.
// Resume must look for it first, and refuse the draft only when the comment is not there.
func TestOversizedCommentResumeLooksForPostedComment(t *testing.T) {
	for _, stage := range []Stage{CommentPending, Uncertain} {
		for _, posted := range []bool{true, false} {
			f, dir := newFake(), t.TempDir()
			if posted {
				f.out["api comments"] = "https://github.com/projectbluefin/dakota/issues/3#c1\n"
			}
			d := draft
			d.ReportID, d.Mode, d.IssueRef, d.Body = "oversized-comment", Confirm, "3", strings.Repeat("x", 60*1024)
			s := &Saved{ReportID: d.ReportID, Stage: stage, Draft: d}
			if stage == CommentPending {
				s.IssueURL, s.GistURL = "https://github.com/projectbluefin/dakota/issues/3", "https://gist.github.com/abc"
			}
			if err := save(dir, s); err != nil {
				t.Fatal(err)
			}
			_, err := Resume(context.Background(), f.exec, dir, d.ReportID)
			if posted && err != nil {
				t.Errorf("stage %v: posted comment not found: %v", stage, err)
			}
			if !posted && (err == nil || !strings.Contains(err.Error(), "not posted")) {
				t.Errorf("stage %v: oversized comment not refused: %v", stage, err)
			}
			if f.count("api --paginate") == 0 {
				t.Errorf("stage %v: refused without looking for the comment: %v", stage, f.calls)
			}
			if f.count("issue comment") != 0 || f.count("gist create") != 0 {
				t.Errorf("stage %v: wrote to GitHub: %v", stage, f.calls)
			}
		}
	}
}
