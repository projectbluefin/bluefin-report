// Package publish files a reviewed report on GitHub via the gh CLI,
// persisting state before every network step so a crash or timeout
// never produces a silent duplicate.
package publish

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Mode int

const (
	NewIssue Mode = iota
	Confirm
	Update
)

// Draft is one report. An Unfinished draft keeps the description as typed in Body and the steps to reproduce in Steps.
type Draft struct {
	ReportID   string // set once when Review opens; Submit with a known ID resumes instead of re-creating
	Mode       Mode
	Repo       string
	Title      string
	Body       string
	Steps      string `json:",omitempty"`
	IssueRef   string
	Attachment []byte
	Queue      string
	Area       string // NewIssue only: "" or desktop, flatpak, gaming, hardware, installer, dx
}

// NewReportID returns a random id that tags every write of one report.
func NewReportID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type Result struct{ IssueURL, GistURL string }

type Exec func(ctx context.Context, stdin []byte, args ...string) (stdout, stderr []byte, err error)

type Stage string

const (
	Reviewed       Stage = "Reviewed"
	IssuePending   Stage = "IssuePending"
	IssueCreated   Stage = "IssueCreated" // issue exists; kind/area labels not yet ensured
	LabelsDone     Stage = "LabelsDone"   // labels ensured; report not yet attached
	GistPending    Stage = "GistPending"  // report public gist not yet created
	GistCreated    Stage = "GistCreated"  // report public gist exists; its link comment not yet posted
	Published      Stage = "Published"
	CommentPending Stage = "CommentPending" // Confirm/Update: report gist done; comment not yet confirmed
	Uncertain      Stage = "Uncertain"
	Unfinished     Stage = "Unfinished" // saved while writing; never published until the user reviews it again
)

// artifactName gives each addition to an existing issue its own report filename.
func artifactName(d Draft) string {
	if d.Mode == Confirm || d.Mode == Update {
		return "systemd-report-" + d.ReportID + ".json"
	}
	return "systemd-report.json"
}

// Saved is the on-disk state of one draft.
type Saved struct {
	ReportID  string
	Account   string // gh login authenticated before the first write; required to resume an uncertain write
	Stage     Stage
	Draft     Draft
	GistURL   string
	IssueURL  string
	StartedAt time.Time
	// Digest covers the reviewed draft; Resume refuses a draft edited on disk.
	// Empty for drafts saved before it existed, which are trusted.
	Digest string `json:",omitempty"`
}

// ErrDraftChanged means a saved draft no longer matches what was reviewed, so Resume will never publish it.
var ErrDraftChanged = errors.New("it was not published. Discard it from Drafts and start a new report")

var ErrNotSignedIn = errors.New("gh is not signed in; run `gh auth login`")

// Repos are the repositories that accept reports; the first three are Bluefin image repositories.
var Repos = []string{"projectbluefin/dakota", "projectbluefin/utah", "ublue-os/bluefin", "tuna-os/bootc-installer", "tuna-os/compass", "projectbluefin/chairlift", "projectbluefin/hplip-printer-app", "projectbluefin/gutenprint-printer-app", "projectbluefin/ghostscript-printer-app", "projectbluefin/ps-printer-app"}

// ErrUnfinished means a draft was saved before review, so it must be reopened and reviewed, not resumed.
var ErrUnfinished = errors.New("this report was saved unfinished. Open it from Drafts to keep writing")

// SaveUnfinished stores d as an Unfinished draft under d.ReportID, replacing an earlier save of
// the same report. It never touches GitHub and refuses to overwrite a report that was reviewed.
func SaveUnfinished(stateDir string, d Draft) error {
	if d.ReportID == "" || strings.ContainsAny(d.ReportID, `/\.`) {
		return fmt.Errorf("bad report id %q", d.ReportID)
	}
	dir := filepath.Join(stateDir, d.ReportID)
	s, err := load(filepath.Join(dir, "state.json"))
	switch {
	case err == nil && s.Stage != Unfinished:
		return fmt.Errorf("report %s is already being published", d.ReportID)
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	d.Attachment = nil
	started := time.Now().UTC()
	if s != nil {
		started = s.StartedAt
	}
	return save(stateDir, &Saved{ReportID: d.ReportID, Stage: Unfinished, Draft: d, StartedAt: started})
}

// Discard deletes a local draft; it never touches GitHub.
func Discard(stateDir, reportID string) error {
	if reportID == "" || strings.ContainsAny(reportID, `/\.`) {
		return fmt.Errorf("bad report id %q", reportID)
	}
	return os.RemoveAll(filepath.Join(stateDir, reportID))
}

// Route returns the repo for the running image's IMAGE_ID, or "" when the image has no report repo.
func Route(imageID string) string {
	switch {
	case imageID == "dakota" || strings.HasPrefix(imageID, "dakota-"):
		return "projectbluefin/dakota"
	case imageID == "utah" || strings.HasPrefix(imageID, "utah-"):
		return "projectbluefin/utah"
	case imageID == "bluefin" || imageID == "bluefin-nvidia-open" ||
		imageID == "bluefin-dx" || imageID == "bluefin-dx-nvidia-open": // Bluefin and Bluefin DX; bluefin-lts is a separate image
		return "ublue-os/bluefin"
	}
	return ""
}

// ParseIssueRef accepts only "N", "#N" or https://github.com/<repo>/issues/N[#...].
func ParseIssueRef(repo, ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	if p := "https://github.com/" + repo + "/issues/"; len(ref) > len(p) && strings.EqualFold(ref[:len(p)], p) {
		ref, _, _ = strings.Cut(ref[len(p):], "#")
	} else {
		ref = strings.TrimPrefix(ref, "#")
	}
	n, err := strconv.Atoi(ref)
	if err != nil || n <= 0 || ref[0] < '1' || ref[0] > '9' {
		return 0, fmt.Errorf("not an issue in %s: %q", repo, ref)
	}
	return n, nil
}

// issueBody is the exact NewIssue payload, including all publisher-added text.
func issueBody(d Draft) string {
	body := d.Body
	if d.Attachment != nil {
		body += "\n\nFull report: `" + artifactName(d) + "`, linked in a comment below"
	}
	body += "\n\n<!-- bluefin-report-id: " + d.ReportID + " -->"
	if d.Queue != "" {
		body += "\n<!-- hive-queue: " + d.Queue + " -->"
	}
	return body
}

// commentBody is the exact Confirm/Update comment, including all publisher-added text.
func commentBody(d Draft, gistURL string) string {
	body := d.Body
	if gistURL != "" {
		body += "\n\nFull report: " + gistURL
	}
	kind := "confirm"
	if d.Mode == Update {
		kind = "update"
	}
	return body + "\n\n<!-- bluefin-report-id: " + d.ReportID + " -->\n<!-- bluefin-report-" + kind + " -->"
}

func validateDraft(d Draft) error {
	switch d.Mode {
	case NewIssue:
		if n := len(issueBody(d)); n > 60*1024 {
			return fmt.Errorf("issue body is %d bytes; the limit is %d bytes including report metadata. Return to Review and shorten the report by at least %d bytes; nothing was published", n, 60*1024, n-60*1024)
		}
	case Confirm, Update:
		if _, err := ParseIssueRef(d.Repo, d.IssueRef); err != nil {
			return err
		}
		// Checked before the public gist is created: GitHub would refuse the comment on every retry.
		// The gist link is not known yet; it fits in the gap between 60 KiB and GitHub's 65,536 characters.
		if n := len(commentBody(d, "")); n > 60*1024 {
			return fmt.Errorf("comment is %d bytes; the limit is %d bytes including report metadata. Return to Review and shorten the report by at least %d bytes; the comment was not posted", n, 60*1024, n-60*1024)
		}
	default:
		return fmt.Errorf("unknown publish mode %d", d.Mode)
	}
	return nil
}

func Submit(ctx context.Context, gh Exec, stateDir string, d Draft) (Result, error) {
	if !slices.Contains(Repos, d.Repo) {
		return Result{}, fmt.Errorf("refusing to publish to %q: not a repository that accepts reports", d.Repo)
	}
	if d.Mode == Confirm || d.Mode == Update {
		n, err := ParseIssueRef(d.Repo, d.IssueRef)
		if err != nil {
			return Result{}, err
		}
		d.IssueRef = strconv.Itoa(n) // stored normalized: run and lookup use it verbatim
	}
	if d.ReportID == "" {
		d.ReportID = NewReportID()
	}
	s, err := load(filepath.Join(stateDir, d.ReportID, "state.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Result{}, err
	}
	if err == nil && s.Stage == Published {
		return Result{IssueURL: s.IssueURL, GistURL: s.GistURL}, nil
	}
	if err := validateDraft(d); err != nil {
		return Result{}, err
	}
	// Same report submitted again: only resume the payload that was reviewed.
	if s != nil {
		saved := s.Draft
		same := saved.ReportID == d.ReportID && saved.Mode == d.Mode && saved.Repo == d.Repo &&
			saved.Title == d.Title && saved.Body == d.Body && saved.IssueRef == d.IssueRef &&
			saved.Queue == d.Queue && saved.Area == d.Area &&
			(saved.Attachment == nil) == (d.Attachment == nil) && bytes.Equal(saved.Attachment, d.Attachment)
		if !same {
			return Result{}, fmt.Errorf("report %s differs from its saved draft; the changed report was not published. Resume the unchanged saved version from Drafts, or start a new report for these edits", d.ReportID)
		}
		return Resume(ctx, gh, stateDir, d.ReportID)
	}
	if err := signedIn(ctx, gh); err != nil {
		return Result{}, err
	}
	// Persist the authenticated identity before the first write so an uncertain write can later
	// be resolved only under the account that started it; a switch to another account must not be
	// able to look the write up as "not found" and resume it as a duplicate.
	account, err := authenticatedAccount(ctx, gh)
	if err != nil {
		return Result{}, err
	}
	if d.Mode == Update { // an update speaks for the original reporter, so only they may post it
		out, errb, err := gh(ctx, nil, "api", "repos/"+d.Repo+"/issues/"+d.IssueRef, "--jq", ".user.login")
		if err != nil {
			return Result{}, fmt.Errorf("could not read who opened issue #%s: %w: %s", d.IssueRef, err, strings.TrimSpace(string(errb)))
		}
		if author := strings.TrimSpace(string(out)); !strings.EqualFold(author, account) {
			return Result{}, fmt.Errorf("issue #%s was opened by %s, but %s is signed in. Only the original reporter can add an update; use Confirm Existing Issue instead", d.IssueRef, author, account)
		}
	}
	s = &Saved{ReportID: d.ReportID, Account: account, Stage: Reviewed, Draft: d, StartedAt: time.Now().UTC()}
	if s.Digest, err = digest(d); err != nil {
		return Result{}, err
	}
	if err := save(stateDir, s); err != nil {
		return Result{}, err
	}
	return run(ctx, gh, stateDir, s)
}

// Resume continues an unfinished draft, resolving Uncertain by lookup first.
func Resume(ctx context.Context, gh Exec, stateDir, reportID string) (Result, error) {
	s, err := load(filepath.Join(stateDir, reportID, "state.json"))
	if err != nil {
		return Result{}, err
	}
	if s.Stage == Unfinished {
		return Result{}, ErrUnfinished
	}
	if !slices.Contains(Repos, s.Draft.Repo) { // drafts saved under older routing
		return Result{}, fmt.Errorf("refusing to publish to %q: not a repository that accepts reports", s.Draft.Repo)
	}
	if s.Stage != Published && s.Digest != "" {
		got, err := digest(s.Draft)
		if err != nil {
			return Result{}, fmt.Errorf("report %s: saved draft is damaged (%v); %w", reportID, err, ErrDraftChanged)
		}
		if got != s.Digest && !matchesScreenshotsEraDigest(s.Draft, s.Digest) {
			return Result{}, fmt.Errorf("report %s was changed on disk after review; %w", reportID, ErrDraftChanged)
		}
	}
	if s.Stage == Published {
		return Result{IssueURL: s.IssueURL, GistURL: s.GistURL}, nil
	}
	// At these stages the comment may already be on GitHub, so look for it before refusing its size.
	if (s.Draft.Mode == Confirm || s.Draft.Mode == Update) && (s.Stage == CommentPending || s.Stage == Uncertain) {
		if _, err := ParseIssueRef(s.Draft.Repo, s.Draft.IssueRef); err != nil {
			return Result{}, err
		}
	} else if err := validateDraft(s.Draft); err != nil {
		return Result{}, err
	}
	if err := signedIn(ctx, gh); err != nil {
		return Result{}, err
	}
	// Interrupted writes, and drafts from older versions that hold no issue yet, are resolved by lookup.
	if s.Stage == Uncertain || s.Stage == GistPending || (s.Stage != Reviewed && s.IssueURL == "") {
		// An uncertain write was started under a specific account. If gh is now signed in as someone
		// else, an account-scoped lookup would miss the original write and resume would duplicate it,
		// so stop with guidance instead of performing another remote write. Drafts saved before the
		// account was recorded (s.Account == "") cannot be bound, so fall back to the plain lookup.
		if s.Account != "" {
			got, err := authenticatedAccount(ctx, gh)
			if err != nil {
				return Result{}, err
			}
			if got != s.Account {
				return Result{}, fmt.Errorf("cannot resume report %s: it was started with gh account %q, but gh is now signed in as %q. Sign back into %q with \"gh auth login\", resume there, or discard this draft and start a new report", s.ReportID, s.Account, got, s.Account)
			}
		}
		if err := lookup(ctx, gh, s); err != nil {
			return Result{}, err
		}
		if err := save(stateDir, s); err != nil {
			return Result{}, err
		}
		if s.Stage != Published { // nothing was posted, so the size limit applies again
			if err := validateDraft(s.Draft); err != nil {
				return Result{}, err
			}
		}
	}
	return run(ctx, gh, stateDir, s)
}

// Pending lists drafts that are not Published.
func Pending(stateDir string) ([]Saved, error) {
	files, err := filepath.Glob(filepath.Join(stateDir, "*", "state.json"))
	if err != nil {
		return nil, err
	}
	var out []Saved
	var errs []error
	for _, f := range files {
		s, err := load(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(filepath.Dir(f)), err))
			continue // one unreadable draft must not hide the others
		}
		if s.Stage != Published {
			out = append(out, *s)
		}
	}
	return out, errors.Join(errs...)
}

// digest hashes everything Review showed: the draft fields.
func digest(d Draft) (string, error) { return digestJSON(d) }

func digestJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d:", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// matchesScreenshotsEraDigest reports whether want is the digest 26.12.1 and earlier gave d, when
// Draft still ended in a Screenshots list. Only a draft reviewed with no screenshots can match:
// one that had them would now publish without them, which is not what Review showed.
func matchesScreenshotsEraDigest(d Draft, want string) bool {
	for _, shots := range [][]string{nil, {}} { // marshalled as null and [] respectively
		got, err := digestJSON(struct {
			Draft
			Screenshots []string
		}{d, shots})
		if err == nil && got == want {
			return true
		}
	}
	return false
}

func save(dir string, s *Saved) error {
	if s.Stage == Published {
		// Once on GitHub, the local copy of the reviewed payload has no use; keep only id and URLs.
		s.Draft.Attachment, s.Draft.Body = nil, ""
	}
	d := filepath.Join(dir, s.ReportID)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(d, "state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(d, "state.json"))
}

func load(path string) (*Saved, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Saved
	return &s, json.Unmarshal(b, &s)
}
