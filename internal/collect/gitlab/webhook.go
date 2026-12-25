// Package gitlab provides a deploy-event source backed by GitLab CI webhooks.
package gitlab

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/pkg/models"
)

// Options configures optional behaviour of the GitLab receiver.
type Options struct {
	// Token is a GitLab access token with read_api scope. When set, each deploy's
	// changed files are fetched from the commit diff so services can be inferred
	// from them, and the merge request that brought it in is looked up; without it
	// the deploy carries neither.
	Token string
	// BaseURL is the GitLab root (default https://gitlab.com); the /api/v4 suffix
	// is added if missing.
	BaseURL string
	// ServiceMap assigns services by repository, so deploys can match a service
	// even without a file list. Nil means the built-in path patterns only.
	ServiceMap *correlate.ServiceMap
	// HTTPClient overrides the client used for API calls (tests).
	HTTPClient *http.Client
}

// WebhookHandler receives GitLab pipeline webhooks and emits DeployEvents.
type WebhookHandler struct {
	secret string
	ch     chan models.DeployEvent
	token  string
	apiURL string
	sm     *correlate.ServiceMap
	client *http.Client

	problem atomic.Value // string: why the latest lookup failed, "" if it worked
}

// Problem says, for a person, why the latest deploy could not be looked up.
func (h *WebhookHandler) Problem() string {
	s, _ := h.problem.Load().(string)
	return s
}

// New creates a WebhookHandler that validates the X-Gitlab-Token header.
func New(secret string, opts Options) *WebhookHandler {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return &WebhookHandler{
		secret: secret,
		ch:     make(chan models.DeployEvent, 256),
		token:  opts.Token,
		apiURL: apiURL(opts.BaseURL),
		sm:     opts.ServiceMap,
		client: client,
	}
}

// apiURL normalises a GitLab root URL to its REST API base.
func apiURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = "https://gitlab.com"
	}
	if !strings.HasSuffix(base, "/api/v4") {
		base += "/api/v4"
	}
	return base
}

// Name implements collect.DeploySource.
func (h *WebhookHandler) Name() string { return "gitlab" }

// Events implements collect.DeploySource.
func (h *WebhookHandler) Events(_ context.Context) (<-chan models.DeployEvent, error) {
	return h.ch, nil
}

// ServeHTTP handles incoming GitLab webhook requests.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := r.Header.Get("X-Gitlab-Token")
	// An empty secret fails closed: it would accept any request that omits the header.
	if h.secret == "" || subtle.ConstantTimeCompare([]byte(token), []byte(h.secret)) == 0 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20)) // it lists every job, so a large pipeline is a large body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	w.WriteHeader(http.StatusAccepted) // ack before heavy work

	go func() {
		if err := h.parse(body); err != nil {
			slog.Error("gitlab: parse webhook", "err", err)
		}
	}()
}

// pipelineEvent is the subset of GitLab's pipeline webhook payload we care about.
type pipelineEvent struct {
	ObjectKind       string `json:"object_kind"`
	ObjectAttributes struct {
		Status     string `json:"status"`
		Ref        string `json:"ref"`
		SHA        string `json:"sha"`
		Source     string `json:"source"`
		FinishedAt string `json:"finished_at"`
	} `json:"object_attributes"`
	User struct {
		Username string `json:"username"`
	} `json:"user"`
	Project struct {
		ID                int64  `json:"id"`
		PathWithNamespace string `json:"path_with_namespace"`
		WebURL            string `json:"web_url"`
	} `json:"project"`
	MergeRequest struct {
		IID   int    `json:"iid"`
		Title string `json:"title"`
	} `json:"merge_request"`
	Commit struct {
		Author struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
}

func (h *WebhookHandler) parse(body []byte) error {
	var ev pipelineEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}
	if ev.ObjectKind != "pipeline" {
		return nil
	}
	if ev.ObjectAttributes.Status != "success" {
		return nil
	}
	if !isDeployBranch(ev.ObjectAttributes.Ref) {
		return nil
	}
	switch ev.ObjectAttributes.Source {
	case "schedule", "merge_request_event", "external_pull_request_event":
		return nil // runs old code again, or code that isn't merged
	}
	if ev.ObjectAttributes.SHA == "" {
		return nil // no commit to key the deploy on
	}

	// When the pipeline finished, not when the commit was written: that can be
	// days earlier.
	occurredAt := time.Now().UTC()
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05 MST"} { // the second is GitLab before 19.0
		if ts, err := time.Parse(layout, ev.ObjectAttributes.FinishedAt); err == nil {
			occurredAt = ts
			break
		}
	}

	deploy := models.DeployEvent{
		// One deploy per (project, commit): pipeline retries and several
		// pipelines for one commit merge instead of duplicating.
		ID:          models.DeployEventID(models.DeploySourceGitLabCI, ev.Project.PathWithNamespace, ev.ObjectAttributes.SHA),
		OccurredAt:  occurredAt.UTC(),
		Source:      models.DeploySourceGitLabCI,
		Repository:  ev.Project.PathWithNamespace,
		Branch:      ev.ObjectAttributes.Ref,
		CommitSHA:   ev.ObjectAttributes.SHA,
		PRNumber:    ev.MergeRequest.IID,
		PRTitle:     ev.MergeRequest.Title,
		Status:      models.DeployStatusSuccess,
		RawPayload:  body,
		Environment: "production",
	}
	// A repository rule gives a service match even before (or without) the file list.
	deploy.InferredServices = h.sm.ForKeys(deploy.Repository)
	if h.token == "" {
		deploy.PRAuthor = author(ev) // the best guess there will be
	}

	select {
	case h.ch <- deploy:
	default:
		slog.Warn("gitlab: event channel full, dropping deploy event", "repo", deploy.Repository)
		return nil
	}

	if h.token != "" {
		h.enrich(deploy, ev.Project.ID, author(ev))
	}
	return nil
}

// author names the person to ask when the merge request's author isn't known:
// whoever triggered the pipeline (usually by merging), else the commit's author.
// GitLab's pipeline event does not say who wrote the merge request.
func author(ev pipelineEvent) string {
	if ev.User.Username != "" {
		return ev.User.Username
	}
	return ev.Commit.Author.Name
}

// enrich looks up the merge request that brought the commit in and the files it
// changed, and re-emits the deploy with them. The enriched event has the same ID,
// so the store merges it into the row already written. The store keeps the first
// author it is given, so fallback is only used here, once the lookup is done.
func (h *WebhookHandler) enrich(deploy models.DeployEvent, projectID int64, fallback string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	project := url.PathEscape(deploy.Repository) // GitLab accepts a URL-encoded path as the project id
	if projectID > 0 {
		project = strconv.FormatInt(projectID, 10)
	}
	mr, mrErr := h.mergeRequest(ctx, project, deploy.CommitSHA)
	if mr != nil {
		deploy.PRNumber, deploy.PRTitle, deploy.PRAuthor = mr.IID, mr.Title, mr.Author.Username
	}
	if deploy.PRAuthor == "" {
		deploy.PRAuthor = fallback
	}
	files, err := h.changedFiles(ctx, project, deploy.CommitSHA)
	deploy.ChangedFiles = files
	deploy.InferredServices = correlate.UnionServices(deploy.InferredServices, h.sm.InferFromFiles(files))

	err = errors.Join(mrErr, err)
	h.problem.Store(friendly(deploy.Repository, err))
	if err != nil {
		slog.Warn("gitlab: could not look up everything about a deploy; without changed files, service match relies on service_map",
			"repo", deploy.Repository, "commit", deploy.CommitSHA, "err", err)
	}
	if deploy.PRAuthor == "" && len(files) == 0 {
		return // nothing to add
	}

	select {
	case h.ch <- deploy:
	case <-ctx.Done():
		slog.Warn("gitlab: dropping enrichment, event queue stayed full", "repo", deploy.Repository)
	}
}

type mergeRequest struct {
	IID    int    `json:"iid"`
	Title  string `json:"title"`
	Author struct {
		Username string `json:"username"`
	} `json:"author"`
	MergeCommitSHA  string `json:"merge_commit_sha"`
	SquashCommitSHA string `json:"squash_commit_sha"`
}

// mergeRequest returns the merged request that brought in the commit, or nil.
// Several can contain it; the one whose merge made the commit wins.
func (h *WebhookHandler) mergeRequest(ctx context.Context, project, sha string) (*mergeRequest, error) {
	var mrs []mergeRequest
	if _, err := h.get(ctx, fmt.Sprintf("%s/projects/%s/repository/commits/%s/merge_requests?state=merged", h.apiURL, project, url.PathEscape(sha)), &mrs); err != nil {
		return nil, err
	}
	for i := range mrs {
		if mrs[i].MergeCommitSHA == sha || mrs[i].SquashCommitSHA == sha {
			return &mrs[i], nil
		}
	}
	if len(mrs) > 0 {
		return &mrs[0], nil
	}
	return nil, nil
}

// apiError is an error answer from GitLab.
type apiError struct {
	path string
	code int
}

func (e *apiError) Error() string { return fmt.Sprintf("GitLab API %s: HTTP %d", e.path, e.code) }

// get reads one JSON answer and returns the number of the next page, if any.
func (h *WebhookHandler) get(ctx context.Context, endpoint string, out any) (next string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("PRIVATE-TOKEN", h.token)
	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", &apiError{path: req.URL.Path, code: resp.StatusCode}
	}
	return resp.Header.Get("X-Next-Page"), json.NewDecoder(resp.Body).Decode(out)
}

// friendly says what to do about a failed lookup.
func friendly(repo string, err error) string {
	var api *apiError
	if !errors.As(err, &api) {
		return "" // it worked, or the network had a hiccup
	}
	switch api.code {
	case http.StatusUnauthorized:
		return "GitLab rejected the access token. It may have expired; create a new one and paste it below."
	case http.StatusForbidden, http.StatusNotFound: // GitLab answers 404 for a project the token can't see
		return "The access token can't read " + repo + ". It needs the read_api scope and at least the Reporter role in that project."
	}
	return ""
}

// CheckToken reports a token GitLab does not accept. Being unable to ask is not
// a verdict on the token.
func CheckToken(ctx context.Context, baseURL, token string) error {
	var api *apiError
	h := New("", Options{Token: token, BaseURL: baseURL})
	if _, err := h.get(ctx, h.apiURL+"/user", &struct{}{}); errors.As(err, &api) && api.code == http.StatusUnauthorized {
		return err
	}
	return nil
}

const (
	diffPageSize = 100
	maxDiffPages = 10 // at most 1000 files; a deploy that large is not a service-level signal
)

// changedFiles lists the paths changed by a commit. For a merge commit GitLab
// diffs against the first parent, i.e. everything the merge brought in.
func (h *WebhookHandler) changedFiles(ctx context.Context, project, sha string) ([]string, error) {
	var files []string
	for page := 1; page <= maxDiffPages; page++ {
		var diffs []struct {
			NewPath     string `json:"new_path"`
			OldPath     string `json:"old_path"`
			DeletedFile bool   `json:"deleted_file"`
		}
		next, err := h.get(ctx, fmt.Sprintf("%s/projects/%s/repository/commits/%s/diff?per_page=%d&page=%d",
			h.apiURL, project, url.PathEscape(sha), diffPageSize, page), &diffs)
		if err != nil {
			return files, err
		}
		for _, d := range diffs {
			if d.DeletedFile {
				files = append(files, d.OldPath)
			} else {
				files = append(files, d.NewPath)
			}
		}
		if next == "" {
			break
		}
	}
	return files, nil
}

func isDeployBranch(ref string) bool {
	switch ref {
	case "main", "master":
		return true
	}
	for _, pfx := range []string{"release/", "deploy/"} {
		if len(ref) > len(pfx) && ref[:len(pfx)] == pfx {
			return true
		}
	}
	return false
}
