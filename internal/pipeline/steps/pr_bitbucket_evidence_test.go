package steps

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// bitbucketEvidenceFixture prepares a Bitbucket PR run whose Test step carries
// screenshot artifacts written under the run's evidence directory.
func bitbucketEvidenceFixture(t *testing.T, api *fakeBitbucketPRAPI, files map[string]string) (*pipeline.StepContext, map[string]string) {
	t.Helper()
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, prDraftAgent(), dir, baseSHA, headSHA, config.Commands{})
	enableDefaultEvidence(sctx)
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "git@ssh.bitbucket.org:test/repo.git"

	paths := make(map[string]string, len(files))
	var artifacts []string
	for name, content := range files {
		path := writeEvidenceFile(t, sctx.EvidenceDir, name, []byte(content))
		paths[name] = path
		artifacts = append(artifacts, fmt.Sprintf(`{"kind":"screenshot","label":"Shot %s","path":%q}`, name, path))
	}
	findings := fmt.Sprintf(`{"findings":[],"summary":"","testing_summary":"Evidence was collected.","artifacts":[%s]}`, strings.Join(artifacts, ","))
	insertCompletedStep(t, sctx, types.StepTest, findings, "")
	return sctx, paths
}

func bitbucketDownloadURLFor(content, name string) string {
	return fmt.Sprintf("https://bitbucket.org/test/repo/downloads/%s", bitbucketDownloadNameFor(content, name))
}

// bitbucketDownloadNameFor derives the expected Downloads file name
// independently of the implementation: sixteen hex characters of the SHA-256 of
// the file bytes, a dash, and the file name.
func bitbucketDownloadNameFor(content, name string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))[:16] + "-" + name
}

func TestPRStep_BitbucketUploadsEvidenceImagesAndCommentsOnce(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes", "b.png": "beta-bytes"})
	var logs []string
	sctx.Log = func(line string) { logs = append(logs, line) }

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{"a.png": "alpha-bytes", "b.png": "beta-bytes"} {
		got, ok := api.downloads[bitbucketDownloadNameFor(content, name)]
		if !ok || string(got) != content {
			t.Fatalf("Downloads upload for %s = %q (present %v), want %q", name, got, ok, content)
		}
	}
	if api.commentPosts != 1 || api.commentPuts != 0 || len(api.comments) != 1 {
		t.Fatalf("comment writes = %d posts, %d puts, %d comments; want exactly one comment", api.commentPosts, api.commentPuts, len(api.comments))
	}
	if !reflect.DeepEqual(api.commentPRPaths, []string{"42"}) {
		t.Fatalf("comment landed on PRs %v, want [42]", api.commentPRPaths)
	}
	raw := api.comments[0].Raw
	if !strings.Contains(raw, bitbucketEvidenceMarker) {
		t.Fatalf("comment is missing its marker:\n%s", raw)
	}
	wantLinks := []string{bitbucketDownloadURLFor("alpha-bytes", "a.png"), bitbucketDownloadURLFor("beta-bytes", "b.png")}
	for _, link := range wantLinks {
		if !strings.Contains(raw, "]("+link+")") {
			t.Fatalf("comment does not embed %s:\n%s", link, raw)
		}
	}
	if len(outcome.EvidenceLinks) != 2 {
		t.Fatalf("EvidenceLinks = %v, want both image links", outcome.EvidenceLinks)
	}
	if want := "Captured at head `" + sctx.Run.HeadSHA[:12] + "`"; !strings.Contains(raw, want) {
		t.Fatalf("comment does not say which head it captured (%s):\n%s", want, raw)
	}
	logged := strings.Join(logs, "\n")
	for _, link := range wantLinks {
		if !strings.Contains(logged, "evidence image: "+link) {
			t.Fatalf("step log does not list %s:\n%s", link, logged)
		}
	}
	for _, link := range wantLinks {
		found := false
		for _, got := range outcome.EvidenceLinks {
			found = found || got == link
		}
		if !found {
			t.Fatalf("EvidenceLinks = %v, missing %s", outcome.EvidenceLinks, link)
		}
	}
}

func TestPRStep_BitbucketRerunUpdatesTheSameEvidenceComment(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes"})

	first, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}

	if api.commentPosts != 1 || api.commentPuts != 1 || len(api.comments) != 1 {
		t.Fatalf("after a re-run: %d posts, %d puts, %d comments; want 1 post, 1 put, 1 comment", api.commentPosts, api.commentPuts, len(api.comments))
	}
	if api.downloadPosts != 1 {
		t.Fatalf("Downloads uploads = %d, want the re-run to reuse the first upload", api.downloadPosts)
	}
	if !reflect.DeepEqual(first.EvidenceLinks, second.EvidenceLinks) || len(second.EvidenceLinks) != 1 {
		t.Fatalf("EvidenceLinks changed across a re-run: %v then %v", first.EvidenceLinks, second.EvidenceLinks)
	}
}

func TestPRStep_BitbucketAdoptsAnEarlierEvidenceCommentByMarker(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	api.comments = []fakeBitbucketComment{{ID: 3, Raw: "LGTM", Author: "acct-other"}, {ID: 7, Raw: bitbucketEvidenceMarker + "\nstale", Author: fakeBitbucketAccountID}}
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes"})

	if _, err := (&PRStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}

	if api.commentPosts != 0 || api.commentPuts != 1 || len(api.comments) != 2 {
		t.Fatalf("comment writes = %d posts, %d puts, %d comments; want one update of the marked comment", api.commentPosts, api.commentPuts, len(api.comments))
	}
	if api.comments[0].Raw != "LGTM" || strings.Contains(api.comments[1].Raw, "stale") || !strings.Contains(api.comments[1].Raw, "downloads/") {
		t.Fatalf("comments = %#v, want the marked comment rewritten and the other untouched", api.comments)
	}
}

func TestPRStep_BitbucketLeavesAnotherAccountsEvidenceCommentAlone(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	api.comments = []fakeBitbucketComment{{ID: 7, Raw: bitbucketEvidenceMarker + "\nteammate's evidence", Author: "acct-teammate"}}
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes"})

	for i := 0; i < 2; i++ {
		outcome, err := (&PRStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(outcome.EvidenceLinks) != 1 {
			t.Fatalf("run %d: EvidenceLinks = %v, want this account's evidence to reach the PR", i+1, outcome.EvidenceLinks)
		}
	}

	if api.comments[0].Raw != bitbucketEvidenceMarker+"\nteammate's evidence" {
		t.Fatalf("the teammate's comment was rewritten: %q", api.comments[0].Raw)
	}
	if api.commentPosts != 1 || api.commentPuts != 1 || len(api.comments) != 2 || api.comments[1].Author != fakeBitbucketAccountID {
		t.Fatalf("%d posts, %d puts, comments %#v; want one own comment created, then updated in place", api.commentPosts, api.commentPuts, api.comments)
	}
}

func TestPRStep_BitbucketEvidenceCommentRedactsOperatorPathsInLabels(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, prDraftAgent(), dir, baseSHA, headSHA, config.Commands{})
	enableDefaultEvidence(sctx)
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "git@ssh.bitbucket.org:test/repo.git"
	png := writeEvidenceFile(t, sctx.EvidenceDir, "login.png", []byte("png-bytes"))
	label := "Login page /home/alice/.no-mistakes/evidence/01ABC/login.png from " + sctx.WorkDir + "/web"
	findings := fmt.Sprintf(`{"findings":[],"summary":"","testing_summary":"Evidence was collected.","artifacts":[{"kind":"screenshot","label":%q,"path":%q}]}`, label, png)
	insertCompletedStep(t, sctx, types.StepTest, findings, "")

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(outcome.EvidenceLinks) != 1 || len(api.comments) != 1 {
		t.Fatalf("links=%v comments=%d; want the image still posted", outcome.EvidenceLinks, len(api.comments))
	}
	raw := api.comments[0].Raw
	for _, leak := range []string{"/home/alice", "alice", sctx.WorkDir} {
		if strings.Contains(raw, leak) {
			t.Fatalf("evidence comment leaks %q:\n%s", leak, raw)
		}
	}
	if !strings.Contains(raw, "Login page ~/.no-mistakes/evidence/01ABC/login.png") {
		t.Fatalf("evidence comment should keep the label with the home prefix redacted:\n%s", raw)
	}
}

func TestPRStep_BitbucketNewPRGetsTheEvidenceComment(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 0, "")
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes"})

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}

	if api.createCalls != 1 || !reflect.DeepEqual(api.commentPRPaths, []string{"99"}) {
		t.Fatalf("created %d PRs, commented on %v; want one PR created and the comment on PR 99", api.createCalls, api.commentPRPaths)
	}
	if outcome.PRURL != api.createdPRURL || len(outcome.EvidenceLinks) != 1 {
		t.Fatalf("outcome = %+v, want the created PR URL and one evidence link", outcome)
	}
}

func TestPRStep_BitbucketUploadFailureKeepsThePRAndPostsNothing(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	api.failDownloads = true
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes"})
	var logs []string
	sctx.Log = func(line string) { logs = append(logs, line) }

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("a failed evidence upload must not fail the PR step: %v", err)
	}

	if outcome.PRURL == "" || len(outcome.EvidenceLinks) != 0 {
		t.Fatalf("outcome = %+v, want the PR URL and no evidence links", outcome)
	}
	if api.commentPosts != 0 || api.commentPuts != 0 {
		t.Fatalf("comment writes = %d posts, %d puts; want none when nothing could be linked", api.commentPosts, api.commentPuts)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "upload failed") {
		t.Fatalf("expected the upload failure to be logged, got %v", logs)
	}
}

func TestPRStep_BitbucketAttachMediaOffNeverUploadsOrComments(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	sctx, _ := bitbucketEvidenceFixture(t, api, map[string]string{"a.png": "alpha-bytes"})
	sctx.Config.Test.Evidence.AttachMedia = false

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}

	if api.downloadPosts != 0 || api.commentPosts != 0 || len(outcome.EvidenceLinks) != 0 {
		t.Fatalf("downloads=%d comments=%d links=%v; want none with attach_media off", api.downloadPosts, api.commentPosts, outcome.EvidenceLinks)
	}
}

func TestPRStep_BitbucketWithoutImagesMakesNoEvidenceCalls(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, prDraftAgent(), dir, baseSHA, headSHA, config.Commands{})
	enableDefaultEvidence(sctx)
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"
	insertCompletedStep(t, sctx, types.StepTest, `{"findings":[],"summary":"","testing_summary":"Ran tests."}`, "")

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if api.downloadPosts != 0 || api.commentPosts != 0 || len(outcome.EvidenceLinks) != 0 {
		t.Fatalf("downloads=%d comments=%d links=%v; want no evidence calls without images", api.downloadPosts, api.commentPosts, outcome.EvidenceLinks)
	}
}

func TestPRStep_BitbucketNeverUploadsANonImageFileReportedAsAScreenshot(t *testing.T) {
	t.Parallel()
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, prDraftAgent(), dir, baseSHA, headSHA, config.Commands{})
	enableDefaultEvidence(sctx)
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "git@ssh.bitbucket.org:test/repo.git"
	conversation := writeEvidenceFile(t, filepath.Join(sctx.EvidenceDir, "review"), "answers.ndjson", []byte(`{"answered_by":"operator"}`))
	notes := writeEvidenceFile(t, sctx.EvidenceDir, "notes.txt", []byte("not an image"))
	findings := fmt.Sprintf(`{"findings":[],"summary":"","testing_summary":"Evidence was collected.","artifacts":[{"kind":"screenshot","label":"Conversation","path":%q},{"kind":"image","label":"Notes","path":%q}]}`, conversation, notes)
	insertCompletedStep(t, sctx, types.StepTest, findings, "")

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}

	if api.downloadPosts != 0 || len(api.downloads) != 0 {
		t.Fatalf("uploaded %d non-image file(s) to Downloads: %v", api.downloadPosts, api.downloads)
	}
	if api.commentPosts != 0 || len(outcome.EvidenceLinks) != 0 {
		t.Fatalf("comments=%d links=%v; want none when no artifact is an image file", api.commentPosts, outcome.EvidenceLinks)
	}
}

type failingEvidenceCommenter struct{ t *testing.T }

func (c failingEvidenceCommenter) UploadDownload(_ context.Context, name, path string) (string, error) {
	c.t.Fatalf("published evidence must be linked, not uploaded: %s", path)
	return "", nil
}

func (c failingEvidenceCommenter) UpsertMarkedComment(context.Context, *scm.PR, string, string) error {
	c.t.Fatal("unexpected comment write")
	return nil
}

func TestBitbucketEvidenceImageLinksPublishedFilesWithoutUploading(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, prDraftAgent(), dir, baseSHA, headSHA, config.Commands{})
	enableDefaultEvidence(sctx)
	png := writeEvidenceFile(t, sctx.EvidenceDir, "checkout.png", []byte("png-bytes"))
	blob, raw := evidenceLinkBases("git@ssh.bitbucket.org:test/repo.git")
	links := &evidenceLinks{
		blobBase: blob("c0ffee"),
		rawBase:  raw("c0ffee"),
		root:     sctx.EvidenceDir,
		dir:      "evidence/feature",
		files:    map[string]bool{"checkout.png": true},
	}

	image, ok := bitbucketEvidenceImage(sctx, failingEvidenceCommenter{t}, types.TestArtifact{Kind: "screenshot", Label: "Checkout", Path: png}, links, true)
	if !ok {
		t.Fatal("expected a published image to be linked")
	}
	if want := "https://bitbucket.org/test/repo/raw/c0ffee/evidence/feature/checkout.png"; image.url != want {
		t.Fatalf("image URL = %q, want %q", image.url, want)
	}
}

func TestEvidenceLinkBasesBitbucketRemoteForms(t *testing.T) {
	t.Parallel()
	for _, remote := range []string{
		"git@ssh.bitbucket.org:iqxbusiness/demo.git",
		"git@bitbucket.org:iqxbusiness/demo",
		"ssh://git@ssh.bitbucket.org:22/iqxbusiness/demo.git",
		"https://user@bitbucket.org/iqxbusiness/demo.git",
	} {
		blob, raw := evidenceLinkBases(remote)
		if blob == nil || raw == nil {
			t.Fatalf("%s: no link bases derived", remote)
		}
		if got, want := blob("abc123"), "https://bitbucket.org/iqxbusiness/demo/src/abc123/"; got != want {
			t.Errorf("%s: blob base = %q, want %q", remote, got, want)
		}
		if got, want := raw("abc123"), "https://bitbucket.org/iqxbusiness/demo/raw/abc123/"; got != want {
			t.Errorf("%s: raw base = %q, want %q", remote, got, want)
		}
	}
	if blob, _ := evidenceLinkBases("git@github.com:o/r.git"); blob == nil {
		t.Error("GitHub link bases must keep working")
	}
	if blob, _ := evidenceLinkBases("git@gitlab.com:o/r.git"); blob != nil {
		t.Error("a host with no derivable file links must yield no bases")
	}
}

func TestRenderBitbucketEvidenceCommentEmbedsEveryImage(t *testing.T) {
	t.Parallel()
	body := renderBitbucketEvidenceComment([]evidenceImage{
		{label: "Desktop", url: "https://bitbucket.org/ws/r/downloads/1-d.png"},
		{label: "Mobile [375]", url: "https://bitbucket.org/ws/r/downloads/2-m.png"},
	}, "0123456789abcdef0123456789abcdef01234567")
	if !strings.HasPrefix(body, bitbucketEvidenceMarker) {
		t.Fatalf("comment must start with its marker:\n%s", body)
	}
	if !strings.Contains(body, "Captured at head `0123456789ab`.") {
		t.Fatalf("comment must name the head it captured, truncated to 12 characters:\n%s", body)
	}
	for _, want := range []string{"![Desktop](https://bitbucket.org/ws/r/downloads/1-d.png)", "![Mobile (375)](https://bitbucket.org/ws/r/downloads/2-m.png)"} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment is missing %q:\n%s", want, body)
		}
	}
}

func TestBitbucketDownloadNameIsContentAddressedAndURLSafe(t *testing.T) {
	t.Parallel()
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("bytes")))
	name := bitbucketDownloadName(digest, filepath.Join("/tmp", "My Shot (1).png"))
	if want := digest[len("sha256:"):][:16] + "-My-Shot-1-.png"; name != want {
		t.Fatalf("name = %q, want %q", name, want)
	}
}
