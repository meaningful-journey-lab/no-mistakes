package steps

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	// bitbucketEvidenceMarker identifies the one evidence comment a run owns on
	// a Bitbucket PR, so a re-run updates it instead of stacking a new one.
	bitbucketEvidenceMarker = "<!-- no-mistakes:evidence -->"

	maxBitbucketEvidenceImages = 50
	maxBitbucketEvidenceBytes  = 10 << 20
)

// prEvidenceCommenter is the part of a forge host that can carry evidence
// images on a PR as one marked comment. bitbucket.Host implements it; the
// other providers render evidence through the PR body or user-attachments.
type prEvidenceCommenter interface {
	UploadDownload(ctx context.Context, name, path string) (string, error)
	UpsertMarkedComment(ctx context.Context, pr *scm.PR, marker, body string) error
}

type evidenceImage struct {
	label string
	url   string
}

var unsafeDownloadNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// publishPREvidenceComment embeds every evidence image of the run in one PR
// comment and returns the image URLs it linked. Commit-pinned links are used
// when test.evidence.store_in_repo published the file; every other local image
// is uploaded to the repository Downloads area unless test.evidence.attach_media
// is off. Any failure keeps the PR as it is and returns nil: the PR already
// exists, and a dead link is worse than none.
func (s *PRStep) publishPREvidenceComment(sctx *pipeline.StepContext, host scm.Host, provider scm.Provider, pr *scm.PR) []string {
	if provider != scm.ProviderBitbucket || pr == nil {
		return nil
	}
	commenter, ok := host.(prEvidenceCommenter)
	if !ok {
		return nil
	}
	steps, rounds, err := loadRunStepsAndRounds(sctx)
	if err != nil {
		sctx.Log(fmt.Sprintf("skipping Bitbucket evidence comment: %v", err))
		return nil
	}
	artifacts := collectPRTestingArtifacts(sctx, steps, rounds)
	if len(artifacts) == 0 {
		return nil
	}

	links := s.runEvidenceLinks(sctx)
	upload := sctx.Config != nil && sctx.Config.Test.Evidence.AttachMedia
	var images []evidenceImage
	seen := make(map[string]bool)
	for _, artifact := range artifacts {
		if len(images) >= maxBitbucketEvidenceImages {
			sctx.Log(fmt.Sprintf("skipping Bitbucket evidence image %s: more than %d images in one PR", artifactLabel(artifact), maxBitbucketEvidenceImages))
			continue
		}
		image, ok := bitbucketEvidenceImage(sctx, commenter, artifact, links, upload)
		if !ok || seen[image.url] {
			continue
		}
		seen[image.url] = true
		images = append(images, image)
	}
	if len(images) == 0 {
		return nil
	}

	body := redactPRContent(prContent{Body: renderBitbucketEvidenceComment(images, sctx.Run.HeadSHA)}, sctx.WorkDir, nmWorktreesRoot()).Body
	if err := commenter.UpsertMarkedComment(sctx.Ctx, pr, bitbucketEvidenceMarker, body); err != nil {
		sctx.Log(fmt.Sprintf("Bitbucket evidence comment failed, keeping the PR as it is: %v", err))
		return nil
	}
	urls := make([]string, 0, len(images))
	for _, image := range images {
		urls = append(urls, image.url)
	}
	sctx.Log(fmt.Sprintf("posted Bitbucket evidence comment with %d image(s)", len(urls)))
	for _, link := range urls {
		sctx.Log("evidence image: " + link)
	}
	return urls
}

func bitbucketEvidenceImage(sctx *pipeline.StepContext, commenter prEvidenceCommenter, artifact types.TestArtifact, links *evidenceLinks, upload bool) (evidenceImage, bool) {
	label := artifactLabel(artifact)
	if artifact.URL != "" {
		if !isImageArtifact(artifact.Kind, artifact.URL) {
			return evidenceImage{}, false
		}
		return evidenceImage{label: label, url: artifact.URL}, true
	}
	if artifact.Path == "" || !isImageArtifact("", artifact.Path) {
		return evidenceImage{}, false
	}
	if !filepath.IsAbs(artifact.Path) {
		sctx.Log(fmt.Sprintf("skipping Bitbucket evidence image %s: path is not an absolute evidence file", label))
		return evidenceImage{}, false
	}
	path := filepath.Clean(artifact.Path)
	if target := links.target(path, true); target != "" {
		return evidenceImage{label: label, url: target}, true
	}
	if !upload {
		sctx.Log(fmt.Sprintf("skipping Bitbucket evidence image %s: it is not published to the repository and test.evidence.attach_media is disabled", label))
		return evidenceImage{}, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBitbucketEvidenceBytes {
		sctx.Log(fmt.Sprintf("skipping Bitbucket evidence image %s: not a non-empty regular file of at most %d MiB", label, maxBitbucketEvidenceBytes>>20))
		return evidenceImage{}, false
	}
	digest, err := mediaFileDigest(path)
	if err != nil {
		sctx.Log(fmt.Sprintf("Bitbucket evidence image %s skipped: fingerprint file: %v", label, err))
		return evidenceImage{}, false
	}
	cached, found, err := sctx.DB.GetRunMediaAttachment(sctx.Run.ID, path, digest)
	if err != nil {
		sctx.Log(fmt.Sprintf("Bitbucket evidence image %s skipped: upload cache: %v", label, err))
		return evidenceImage{}, false
	}
	if found {
		return evidenceImage{label: label, url: cached.URL}, true
	}
	name := bitbucketDownloadName(digest, path)
	url, err := commenter.UploadDownload(sctx.Ctx, name, path)
	if err != nil {
		sctx.Log(fmt.Sprintf("Bitbucket evidence image %s upload failed: %v", label, err))
		return evidenceImage{}, false
	}
	if strings.TrimSpace(url) == "" {
		sctx.Log(fmt.Sprintf("Bitbucket evidence image %s upload returned no URL", label))
		return evidenceImage{}, false
	}
	if err := sctx.DB.UpsertRunMediaAttachment(sctx.Run.ID, db.RunMediaAttachment{Path: path, Digest: digest, URL: url}); err != nil {
		sctx.Log(fmt.Sprintf("warning: failed to cache Bitbucket evidence upload for %s: %v", label, err))
	}
	return evidenceImage{label: label, url: url}, true
}

// bitbucketDownloadName names an upload after its content digest so a re-run
// of identical bytes replaces itself and different bytes never overwrite an
// image an earlier comment still links.
func bitbucketDownloadName(digest, path string) string {
	hash := strings.TrimPrefix(digest, "sha256:")
	if len(hash) > 16 {
		hash = hash[:16]
	}
	base := unsafeDownloadNameChars.ReplaceAllString(filepath.Base(path), "-")
	return hash + "-" + base
}

func renderBitbucketEvidenceComment(images []evidenceImage, headSHA string) string {
	var b strings.Builder
	b.WriteString(bitbucketEvidenceMarker)
	b.WriteString("\n## Evidence\n")
	if head := strings.TrimSpace(headSHA); head != "" {
		if len(head) > 12 {
			head = head[:12]
		}
		b.WriteString("\nCaptured at head `")
		b.WriteString(head)
		b.WriteString("`.\n")
	}
	for _, image := range images {
		b.WriteString("\n**")
		b.WriteString(markdownAltText(image.label))
		b.WriteString("**\n\n![")
		b.WriteString(markdownAltText(image.label))
		b.WriteString("](")
		b.WriteString(image.url)
		b.WriteString(")\n")
	}
	return b.String()
}

func loadRunStepsAndRounds(sctx *pipeline.StepContext) ([]*db.StepResult, map[string][]*db.StepRound, error) {
	steps, err := sctx.DB.GetStepsByRun(sctx.Run.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("query step results: %w", err)
	}
	rounds := make(map[string][]*db.StepRound, len(steps))
	for _, sr := range steps {
		r, err := sctx.DB.GetRoundsByStep(sr.RoundsStepID())
		if err != nil {
			slog.Warn("failed to query rounds for step", "step", sr.StepName, "error", err)
			continue
		}
		rounds[sr.ID] = r
	}
	return steps, rounds, nil
}
