package bitbucket

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/scm"
)

func newCommentTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClientFromEnv([]string{
		"NO_MISTAKES_BITBUCKET_EMAIL=me@example.com",
		"NO_MISTAKES_BITBUCKET_API_TOKEN=secret",
		"NO_MISTAKES_BITBUCKET_API_BASE_URL=" + server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestListPRCommentsFollowsPagination(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2.0/repositories/ws/repo/pullrequests/7/comments" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `{"values":[{"id":3,"deleted":true,"content":{"raw":"gone"}}]}`)
			return
		}
		fmt.Fprintf(w, `{"values":[{"id":1,"content":{"raw":"first"}},{"id":2,"content":{"raw":"second"}}],"next":"%s%s?page=2"}`, server.URL, r.URL.Path)
	}))
	t.Cleanup(server.Close)
	client, err := NewClientFromEnv([]string{
		"NO_MISTAKES_BITBUCKET_EMAIL=me@example.com",
		"NO_MISTAKES_BITBUCKET_API_TOKEN=secret",
		"NO_MISTAKES_BITBUCKET_API_BASE_URL=" + server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	comments, err := client.ListPRComments(context.Background(), RepoRef{Workspace: "ws", RepoSlug: "repo"}, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 3 || comments[0].Raw != "first" || comments[1].ID != 2 || !comments[2].Deleted {
		t.Fatalf("comments = %#v, want 3 across both pages with the deleted one flagged", comments)
	}
}

func TestPRCommentWritesSendRawContent(t *testing.T) {
	type seen struct{ method, path, raw string }
	var got []seen
	client := newCommentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Content struct {
				Raw string `json:"raw"`
			} `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		got = append(got, seen{r.Method, r.URL.Path, payload.Content.Raw})
		if user, pass, ok := r.BasicAuth(); !ok || user != "me@example.com" || pass != "secret" {
			t.Fatalf("basic auth = %q/%q/%v", user, pass, ok)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":55,"content":{"raw":"ok"}}`)
	})
	repo := RepoRef{Workspace: "ws", RepoSlug: "repo"}

	created, err := client.CreatePRComment(context.Background(), repo, 7, "hello")
	if err != nil || created.ID != 55 {
		t.Fatalf("CreatePRComment = %#v, %v", created, err)
	}
	if _, err := client.UpdatePRComment(context.Background(), repo, 7, 55, "edited"); err != nil {
		t.Fatal(err)
	}
	want := []seen{
		{http.MethodPost, "/2.0/repositories/ws/repo/pullrequests/7/comments", "hello"},
		{http.MethodPut, "/2.0/repositories/ws/repo/pullrequests/7/comments/55", "edited"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("requests = %#v, want %#v", got, want)
	}
}

func TestUploadDownloadPostsMultipartFilesField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, []byte("png-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	var fileName, content string
	client := newCommentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/2.0/repositories/ws/repo/downloads" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil {
			t.Fatal(err)
		}
		if part.FormName() != "files" {
			t.Fatalf("form field = %q, want files", part.FormName())
		}
		data, _ := io.ReadAll(part)
		fileName, content = part.FileName(), string(data)
		w.WriteHeader(http.StatusCreated)
	})

	url, err := client.UploadDownload(context.Background(), RepoRef{Workspace: "ws", RepoSlug: "repo"}, "abc 1-shot.png", path)
	if err != nil {
		t.Fatal(err)
	}
	if fileName != "abc 1-shot.png" || content != "png-bytes" {
		t.Fatalf("uploaded %q = %q", fileName, content)
	}
	if want := "https://bitbucket.org/ws/repo/downloads/abc%201-shot.png"; url != want {
		t.Fatalf("download URL = %q, want %q", url, want)
	}
}

func TestUploadDownloadSurfacesAPIFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	client := newCommentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "quota exceeded", http.StatusForbidden)
	})
	_, err := client.UploadDownload(context.Background(), RepoRef{Workspace: "ws", RepoSlug: "repo"}, "shot.png", path)
	if err == nil || !strings.Contains(err.Error(), "status 403") || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("error = %v, want status 403 with body", err)
	}
}

func TestUpsertMarkedCommentUpdatesOnlyTheCallersOwnLiveComment(t *testing.T) {
	const marker = "<!-- marker -->"
	comments := []fakeComment{
		{1, "unrelated", "acct-me"},
		{2, "deleted " + marker, "acct-me"},
		{3, marker + " theirs", "acct-other"},
		{4, marker + " mine", "acct-me"},
	}
	deleted := map[int]bool{2: true}
	var posts, puts []string
	client := newCommentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/2.0/user":
			fmt.Fprint(w, `{"account_id":"acct-me"}`)
		case r.Method == http.MethodGet:
			values := make([]string, 0)
			for _, c := range comments {
				raw, _ := json.Marshal(c.raw)
				values = append(values, fmt.Sprintf(`{"id":%d,"deleted":%v,"content":{"raw":%s},"user":{"account_id":%q}}`, c.id, deleted[c.id], raw, c.author))
			}
			fmt.Fprintf(w, `{"values":[%s]}`, strings.Join(values, ","))
		case r.Method == http.MethodPut:
			puts = append(puts, r.URL.Path)
			fmt.Fprint(w, `{"id":4,"content":{"raw":"x"}}`)
		case r.Method == http.MethodPost:
			posts = append(posts, r.URL.Path)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":9,"content":{"raw":"x"}}`)
		}
	})
	host := NewHost(client, RepoRef{Workspace: "ws", RepoSlug: "repo"}, false)
	pr := &scm.PR{Number: "7"}

	if err := host.UpsertMarkedComment(context.Background(), pr, marker, marker+" new"); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 0 || len(puts) != 1 || puts[0] != "/2.0/repositories/ws/repo/pullrequests/7/comments/4" {
		t.Fatalf("posts=%v puts=%v, want one PUT to the caller's own live marked comment 4 and no POST", posts, puts)
	}

	comments = comments[:3]
	posts, puts = nil, nil
	if err := host.UpsertMarkedComment(context.Background(), pr, marker, marker+" new"); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 1 || len(puts) != 0 {
		t.Fatalf("posts=%v puts=%v, want one POST when the only live marked comment is another account's", posts, puts)
	}

	if err := host.UpsertMarkedComment(context.Background(), pr, marker, "no marker in body"); err == nil {
		t.Fatal("expected a body without its marker to be refused")
	}
}

func TestCurrentAccountIDReadsTheAuthenticatedAccount(t *testing.T) {
	client := newCommentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/2.0/user" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"account_id":"557058:abc","display_name":"Me"}`)
	})
	got, err := client.CurrentAccountID(context.Background())
	if err != nil || got != "557058:abc" {
		t.Fatalf("CurrentAccountID = %q, %v", got, err)
	}

	empty := newCommentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"display_name":"Me"}`)
	})
	if _, err := empty.CurrentAccountID(context.Background()); err == nil {
		t.Fatal("expected a response without account_id to be refused")
	}
}

type fakeComment struct {
	id     int
	raw    string
	author string
}
