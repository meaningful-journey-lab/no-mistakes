package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/spf13/cobra"
)

func TestAxiStatusListsEvidenceLinksNextToThePR(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repo, err := d.InsertRepo(t.TempDir(), "git@ssh.bitbucket.org:ws/repo.git", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "head", "base")
	if err != nil {
		t.Fatal(err)
	}
	const prURL = "https://bitbucket.org/ws/repo/pull-requests/7"
	links := []string{
		"https://bitbucket.org/ws/repo/downloads/0123456789abcdef-a.png",
		"https://bitbucket.org/ws/repo/raw/c0ffee/evidence/b.png",
	}
	if err := d.UpdateRunPRURL(run.ID, prURL); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunEvidenceLinks(run.ID, links); err != nil {
		t.Fatal(err)
	}
	stored, err := d.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}

	views := map[string]runView{
		"from db":  runViewFromDB(stored, nil, d),
		"from ipc": runViewFromIPC(&ipc.RunInfo{ID: stored.ID, PRURL: stored.PRURL, EvidenceLinks: stored.EvidenceLinks}),
	}
	for name, view := range views {
		var out bytes.Buffer
		render := &cobra.Command{}
		render.SetOut(&out)
		emitDoc(render, runObjectField(view))
		rendered := out.String()
		prAt := strings.Index(rendered, prURL)
		if prAt < 0 {
			t.Fatalf("%s: status is missing the PR URL:\n%s", name, rendered)
		}
		for _, link := range links {
			at := strings.Index(rendered, link)
			if at < 0 {
				t.Fatalf("%s: status is missing evidence link %s:\n%s", name, link, rendered)
			}
			if at < prAt {
				t.Errorf("%s: evidence link %s is listed before the PR URL:\n%s", name, link, rendered)
			}
		}
	}

	var out bytes.Buffer
	render := &cobra.Command{}
	render.SetOut(&out)
	emitDoc(render, runObjectField(runViewFromIPC(&ipc.RunInfo{ID: stored.ID, PRURL: stored.PRURL})))
	if strings.Contains(out.String(), "evidence") {
		t.Errorf("a run with no evidence links must not render an evidence field:\n%s", out.String())
	}
}
