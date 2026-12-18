package bitbucket

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Comment is one pull-request comment. Raw is the Markdown source as written.
type Comment struct {
	ID       int
	Raw      string
	Deleted  bool
	AuthorID string
}

type bitbucketComment struct {
	ID      int  `json:"id"`
	Deleted bool `json:"deleted"`
	Content struct {
		Raw string `json:"raw"`
	} `json:"content"`
	User struct {
		AccountID string `json:"account_id"`
	} `json:"user"`
}

func (c bitbucketComment) toComment() *Comment {
	return &Comment{ID: c.ID, Raw: c.Content.Raw, Deleted: c.Deleted, AuthorID: c.User.AccountID}
}

// CurrentAccountID returns the Atlassian account ID the configured credentials
// authenticate as.
func (c *Client) CurrentAccountID(ctx context.Context) (string, error) {
	var response struct {
		AccountID string `json:"account_id"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/2.0/user", nil, nil, &response); err != nil {
		return "", err
	}
	if strings.TrimSpace(response.AccountID) == "" {
		return "", fmt.Errorf("decode Bitbucket user: missing account_id")
	}
	return response.AccountID, nil
}

func (c *Client) ListPRComments(ctx context.Context, repo RepoRef, prID int) ([]Comment, error) {
	query := url.Values{}
	query.Set("pagelen", "100")

	next := fmt.Sprintf("%s/%d/comments?%s", repoPRPath(repo), prID, query.Encode())
	comments := make([]Comment, 0)
	for next != "" {
		var response struct {
			Values []bitbucketComment `json:"values"`
			Next   string             `json:"next"`
		}
		if err := c.doJSONPathOrURL(ctx, http.MethodGet, next, nil, &response); err != nil {
			return nil, err
		}
		for _, value := range response.Values {
			comments = append(comments, *value.toComment())
		}
		if response.Next == "" {
			break
		}
		validatedNext, err := c.validatePaginationURL(response.Next)
		if err != nil {
			return nil, err
		}
		next = validatedNext
	}
	return comments, nil
}

func (c *Client) CreatePRComment(ctx context.Context, repo RepoRef, prID int, raw string) (*Comment, error) {
	var response bitbucketComment
	path := fmt.Sprintf("%s/%d/comments", repoPRPath(repo), prID)
	if err := c.doJSON(ctx, http.MethodPost, path, nil, commentRequestBody(raw), &response); err != nil {
		return nil, err
	}
	return response.toComment(), nil
}

func (c *Client) UpdatePRComment(ctx context.Context, repo RepoRef, prID, commentID int, raw string) (*Comment, error) {
	var response bitbucketComment
	path := fmt.Sprintf("%s/%d/comments/%d", repoPRPath(repo), prID, commentID)
	if err := c.doJSON(ctx, http.MethodPut, path, nil, commentRequestBody(raw), &response); err != nil {
		return nil, err
	}
	return response.toComment(), nil
}

func commentRequestBody(raw string) map[string]any {
	return map[string]any{"content": map[string]string{"raw": raw}}
}

// UploadDownload uploads the local file at path to the repository's Downloads
// area under name and returns the browser URL it is served from. A download
// with the same name is replaced, so callers pick a name that is unique to the
// file's content.
func (c *Client) UploadDownload(ctx context.Context, repo RepoRef, name, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open download file: %w", err)
	}
	defer f.Close()

	var payload bytes.Buffer
	writer := multipart.NewWriter(&payload)
	part, err := writer.CreateFormFile("files", filepath.Base(name))
	if err != nil {
		return "", fmt.Errorf("build Bitbucket download request: %w", err)
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", fmt.Errorf("read download file: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("build Bitbucket download request: %w", err)
	}

	apiPath := fmt.Sprintf("/2.0/repositories/%s/%s/downloads", repo.Workspace, repo.RepoSlug)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+apiPath, &payload)
	if err != nil {
		return "", fmt.Errorf("build Bitbucket request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.SetBasicAuth(c.email, c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("Bitbucket POST %s: %w", apiPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("Bitbucket POST %s: status %d: %s", apiPath, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return fmt.Sprintf("https://bitbucket.org/%s/%s/downloads/%s", repo.Workspace, repo.RepoSlug, url.PathEscape(filepath.Base(name))), nil
}
