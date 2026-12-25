package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/pkg/models"
)

// WebhookHandler receives GitHub webhook events and converts them to DeployEvents.
// Register it for the `workflow_run` event and, optionally, `deployment_status`
// in the GitHub webhook settings.
//
// One commit is one deploy: every event kind and every workflow for a commit
// resolves to the same deterministic ID (see models.DeployEventID), and the
// store merges them. GitHub redeliveries are therefore idempotent.
type WebhookHandler struct {
	secret    []byte
	workflows []string // deploy workflow name/path patterns; empty = any workflow
	events    chan models.DeployEvent
	enricher  *enricher // nil without a token: PR enrichment is off
	sm        *correlate.ServiceMap
	problem   atomic.Value // string: why the latest lookup failed, "" if it worked
}

// Problem says, for a person, why the latest deploy could not be looked up.
func (h *WebhookHandler) Problem() string {
	s, _ := h.problem.Load().(string)
	return s
}

// NewWebhookHandler creates a handler that validates HMAC signatures using secret.
// A non-empty ghToken enables PR/changed-file enrichment via the GitHub API;
// without one, events are stored with no PR metadata. deployWorkflows restricts
// which workflows count as deploys (matched case-insensitively, with `*` globs,
// against the workflow's name and file path); empty accepts any workflow.
// serviceMap (may be nil) assigns services by repository, so deploys can match a
// spiking service even without a token, when no changed files are known.
func NewWebhookHandler(secret, ghToken string, deployWorkflows []string, serviceMap *correlate.ServiceMap) *WebhookHandler {
	h := &WebhookHandler{
		secret:    []byte(secret),
		workflows: cleanPatterns(deployWorkflows),
		events:    make(chan models.DeployEvent, 256),
		sm:        serviceMap,
	}
	if ghToken != "" {
		h.enricher = newEnricher(ghToken, serviceMap)
	}
	return h
}

// Name implements collect.DeploySource.
func (h *WebhookHandler) Name() string { return string(models.DeploySourceGitHubActions) }

// Events implements collect.DeploySource — returns the internal channel.
// The channel is never closed; it stays open as long as the server runs.
func (h *WebhookHandler) Events(ctx context.Context) (<-chan models.DeployEvent, error) {
	return h.events, nil
}

// ServeHTTP handles POST /webhooks/github.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20)) // 2 MB cap
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}

	if !h.verifySignature(r.Header.Get("X-Hub-Signature-256"), body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	// GitHub's default content type wraps the JSON in a form. The signature covers
	// the body as sent, so this comes after the check.
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		form, err := url.ParseQuery(string(body))
		if err != nil || form.Get("payload") == "" {
			http.Error(w, "malformed payload", http.StatusBadRequest)
			return
		}
		body = []byte(form.Get("payload"))
	}

	status := http.StatusAccepted // also for event types we deliberately ignore
	switch r.Header.Get("X-GitHub-Event") {
	case "workflow_run":
		status = h.handleWorkflowRun(body)
	case "deployment_status":
		status = h.handleDeploymentStatus(body)
	case "ping":
		status = http.StatusOK
	}

	switch status {
	case http.StatusServiceUnavailable:
		// The event was NOT queued. The delivery shows as failed in the webhook's
		// "Recent Deliveries"; redelivering it (UI or API) is safe because deploy
		// IDs are deterministic, so it cannot create a duplicate.
		w.Header().Set("Retry-After", "30")
		http.Error(w, "event queue full, retry later", status)
	case http.StatusBadRequest:
		http.Error(w, "malformed payload", status)
	default:
		w.WriteHeader(status)
	}
}

func (h *WebhookHandler) handleWorkflowRun(body []byte) int {
	var payload WorkflowRunPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		slog.Warn("github: failed to parse workflow_run payload", "err", err)
		return http.StatusBadRequest
	}

	run := payload.WorkflowRun
	// Only completed successful runs of something that is actually a deploy.
	if run.Status != "completed" || run.Conclusion != "success" || !isDeployRun(run, h.workflows) {
		return http.StatusAccepted
	}

	event := eventFromRun(payload.Repository.FullName, run)
	event.RawPayload = body
	return h.dispatch(event)
}

// handleDeploymentStatus handles GitHub's Deployments API: the canonical deploy
// signal for teams that use it. Only successful production deployments count —
// a staging deploy of the same commit must not set the deploy time, because
// events for one commit merge into one row.
func (h *WebhookHandler) handleDeploymentStatus(body []byte) int {
	var p DeploymentStatusPayload
	if err := json.Unmarshal(body, &p); err != nil {
		slog.Warn("github: failed to parse deployment_status payload", "err", err)
		return http.StatusBadRequest
	}

	if p.DeploymentStatus.State != "success" || p.Deployment.SHA == "" || p.Repository.FullName == "" ||
		!isProductionEnvironment(p.Deployment.Environment) {
		return http.StatusAccepted
	}

	occurredAt := p.DeploymentStatus.CreatedAt
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	event := models.DeployEvent{
		ID:          models.DeployEventID(models.DeploySourceGitHubActions, p.Repository.FullName, p.Deployment.SHA),
		OccurredAt:  occurredAt.UTC(),
		Source:      models.DeploySourceGitHubActions,
		Repository:  p.Repository.FullName,
		Branch:      p.Deployment.Ref,
		CommitSHA:   p.Deployment.SHA,
		Environment: p.Deployment.Environment,
		Status:      models.DeployStatusSuccess,
		RawPayload:  body,
	}
	return h.dispatch(event)
}

// dispatch queues the event without blocking the webhook response and, when a
// token is configured, starts background PR enrichment. It returns 202, or 503
// when the queue is full.
func (h *WebhookHandler) dispatch(event models.DeployEvent) int {
	// A repository rule gives a service match straight away, and without a token.
	event.InferredServices = correlate.UnionServices(event.InferredServices, h.sm.ForKeys(event.Repository))

	select {
	case h.events <- event:
	default:
		slog.Warn("github: event queue full, asking sender to retry",
			"repo", event.Repository, "commit", event.CommitSHA)
		return http.StatusServiceUnavailable
	}

	if h.enricher != nil {
		go h.enrichAsync(event)
	}
	return http.StatusAccepted
}

func (h *WebhookHandler) enrichAsync(event models.DeployEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	enriched, err := h.enricher.Enrich(ctx, event)
	h.problem.Store(friendly(event.Repository, err))
	if err != nil {
		slog.Warn("github: could not look up everything about a deploy", "repo", event.Repository, "commit", event.CommitSHA, "err", err)
	}
	if enriched.PRNumber == 0 && enriched.PRAuthor == "" && len(enriched.ChangedFiles) == 0 {
		return // nothing to add to the stored event
	}

	// The enriched copy has the same ID, so the store merges it into the
	// original row. Bounded by ctx so this goroutine can't block forever if
	// the consumer has stopped (shutdown).
	select {
	case h.events <- *enriched:
	case <-ctx.Done():
		slog.Warn("github: dropping enrichment, event queue stayed full", "repo", event.Repository, "commit", event.CommitSHA)
	}
}

// eventFromRun builds the (unenriched) DeployEvent for a workflow run. The ID
// depends only on repository and commit, never on the delivery or the run.
func eventFromRun(repo string, run WorkflowRun) models.DeployEvent {
	return models.DeployEvent{
		ID:          models.DeployEventID(models.DeploySourceGitHubActions, repo, run.HeadSHA),
		OccurredAt:  run.UpdatedAt.UTC(),
		Source:      models.DeploySourceGitHubActions,
		Repository:  repo,
		Branch:      run.HeadBranch,
		CommitSHA:   run.HeadSHA,
		Environment: inferEnvironment(run.HeadBranch),
		Status:      models.DeployStatusSuccess,
	}
}

// deployTriggers are the workflow triggers that can mean "new code reached
// production". Everything else — notably `schedule` and the pull_request
// family — is excluded: scheduled runs execute against whatever HEAD is,
// possibly days old, and PR runs are not deploys at all.
//
// "workflow_run" is included on purpose: a deploy workflow chained off CI
// (`on: workflow_run: workflows: [CI]`) reports exactly that trigger. Without it
// the commonest CI→deploy layout would record no deploys at all. It is safe
// because the branch filter still applies and the store keeps the earliest time.
var deployTriggers = map[string]bool{
	"push":                true,
	"workflow_dispatch":   true,
	"repository_dispatch": true,
	"release":             true,
	"workflow_run":        true,
}

// isDeployRun reports whether a (completed, successful) workflow run should
// count as a deploy: a deploy-like trigger, a production branch, and, when
// patterns are configured, a matching workflow name or file path.
func isDeployRun(run WorkflowRun, patterns []string) bool {
	return deployTriggers[run.Event] &&
		isDeployBranch(run.HeadBranch) &&
		matchesWorkflow(run, patterns)
}

// matchesWorkflow reports whether run's workflow name or file path (full path
// or base name) matches any pattern. No patterns means every workflow matches.
func matchesWorkflow(run WorkflowRun, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	file := run.Path
	if i := strings.IndexByte(file, '@'); i >= 0 {
		file = file[:i] // strip the "@refs/heads/main" suffix
	}
	candidates := []string{run.Name, file, path.Base(file)}
	for _, pat := range patterns {
		for _, c := range candidates {
			if c != "" && globFold(pat, c) {
				return true
			}
		}
	}
	return false
}

// globFold is a case-insensitive path.Match that falls back to plain equality
// for a malformed pattern.
func globFold(pattern, name string) bool {
	pattern, name = strings.ToLower(pattern), strings.ToLower(name)
	if ok, err := path.Match(pattern, name); err == nil {
		return ok
	}
	return pattern == name
}

func cleanPatterns(in []string) []string {
	var out []string
	for _, p := range in {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// isProductionEnvironment reports whether a Deployments API environment name
// looks like production: "production", "prod", "prod-eu", "prod2", "live". It
// uses the same word-by-word reading as the scorer's tag matching, so "preprod",
// "pre-production", "non-prod" and "staging-production-like" (all staging in
// practice) are rejected even though they contain "prod".
func isProductionEnvironment(env string) bool {
	return correlate.EnvClass(env) == correlate.EnvProd
}

func (h *WebhookHandler) verifySignature(sigHeader string, body []byte) bool {
	// Never accept unsigned traffic: an HMAC keyed with an empty secret is
	// computable by anyone, so an empty secret must fail closed.
	if len(h.secret) == 0 {
		return false
	}
	if !strings.HasPrefix(sigHeader, "sha256=") {
		return false
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(sigHeader, "sha256="))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, h.secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), sig)
}

// isDeployBranch returns true for branch names that typically gate production deploys.
func isDeployBranch(branch string) bool {
	branch = strings.ToLower(branch)
	return branch == "main" ||
		branch == "master" ||
		strings.HasPrefix(branch, "release/") ||
		strings.HasPrefix(branch, "deploy/")
}

// inferEnvironment maps a branch name to an environment label.
func inferEnvironment(branch string) string {
	branch = strings.ToLower(branch)
	switch {
	case branch == "main" || branch == "master":
		return "prod"
	case strings.HasPrefix(branch, "release/"):
		return "prod"
	case strings.HasPrefix(branch, "staging"):
		return "staging"
	default:
		return "unknown"
	}
}

// enricher fetches PR metadata and changed files from the GitHub REST API.
type enricher struct {
	token   string
	client  *http.Client
	baseURL string // GitHub API root; overridable for tests and GitHub Enterprise
	sm      *correlate.ServiceMap
}

func newEnricher(token string, sm *correlate.ServiceMap) *enricher {
	return &enricher{
		token:   token,
		client:  &http.Client{Timeout: 20 * time.Second},
		baseURL: "https://api.github.com",
		sm:      sm,
	}
}

// Enrich fills in who made event's commit and which files it changed: from the
// pull request that brought it in, or from the commit itself when there was none.
// The event is usable even when an error is returned; it then lacks what could
// not be read.
//
// A workflow run also lists pull requests, but those are only open ones that
// share its branch, "not necessarily" the ones that triggered it (GitHub's API
// description), so on main they would name the wrong change.
func (e *enricher) Enrich(ctx context.Context, event models.DeployEvent) (*models.DeployEvent, error) {
	repo, sha := event.Repository, event.CommitSHA

	pr, err := e.findPRForCommit(ctx, repo, sha)
	if err != nil {
		err = fmt.Errorf("finding the pull request: %w", err)
	}
	var files []string
	var filesErr error
	if pr != nil {
		event.PRNumber, event.PRTitle, event.PRAuthor = pr.Number, pr.Title, pr.User.Login
		event.PRLabels = extractLabels(pr.Labels)
		if files, filesErr = e.fetchChangedFiles(ctx, repo, pr.Number); filesErr != nil {
			filesErr = fmt.Errorf("reading the pull request's files: %w", filesErr)
		}
	} else {
		var c *Commit
		if c, filesErr = e.fetchCommit(ctx, repo, sha); filesErr != nil {
			filesErr = fmt.Errorf("reading the commit: %w", filesErr)
		} else {
			if event.PRAuthor = c.Commit.Author.Name; c.Author != nil && c.Author.Login != "" {
				event.PRAuthor = c.Author.Login
			}
			files = filenames(c.Files)
		}
	}

	event.ChangedFiles = files
	// Union with what the event already carries (a repository rule): evidence
	// from files adds to it.
	event.InferredServices = correlate.UnionServices(event.InferredServices, e.sm.InferFromFiles(files))
	return &event, errors.Join(err, filesErr)
}

const (
	filesPageSize = 100
	maxFilePages  = 10 // a deploy of more files says little about any one service
)

func (e *enricher) fetchChangedFiles(ctx context.Context, repo string, prNumber int) ([]string, error) {
	var names []string
	for page := 1; page <= maxFilePages; page++ {
		var files []File
		if err := e.get(ctx, fmt.Sprintf("%s/repos/%s/pulls/%d/files?per_page=%d&page=%d", e.baseURL, repo, prNumber, filesPageSize, page), &files); err != nil {
			return names, err
		}
		names = append(names, filenames(files)...)
		if len(files) < filesPageSize {
			break
		}
	}
	return names, nil
}

func (e *enricher) fetchCommit(ctx context.Context, repo, sha string) (*Commit, error) {
	var c Commit
	if err := e.get(ctx, fmt.Sprintf("%s/repos/%s/commits/%s", e.baseURL, repo, sha), &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func filenames(files []File) []string {
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Filename)
	}
	return names
}

// findPRForCommit returns the merged pull request that brought in the commit, or
// one whose latest commit it is (a branch deployed before merging), or nil.
func (e *enricher) findPRForCommit(ctx context.Context, repo, sha string) (*PullRequest, error) {
	var prs []PullRequest
	if err := e.get(ctx, fmt.Sprintf("%s/repos/%s/commits/%s/pulls", e.baseURL, repo, sha), &prs); err != nil {
		return nil, err
	}
	for i := range prs {
		if prs[i].MergedAt != nil {
			return &prs[i], nil
		}
	}
	for i := range prs {
		if prs[i].Head.SHA == sha {
			return &prs[i], nil
		}
	}
	return nil, nil
}

// apiError is an error answer from GitHub.
type apiError struct {
	path string
	code int
}

func (e *apiError) Error() string { return fmt.Sprintf("GitHub API %s: HTTP %d", e.path, e.code) }

// friendly says what to do about a failed lookup.
func friendly(repo string, err error) string {
	var api *apiError
	if !errors.As(err, &api) {
		return "" // it worked, or the network had a hiccup
	}
	switch api.code {
	case http.StatusUnauthorized:
		return "GitHub rejected the access token. It may have expired; create a new one and paste it below."
	case http.StatusForbidden, http.StatusNotFound: // GitHub answers 404 for a repository the token can't see
		return "The access token can't read " + repo + ". Give it that repository, with read-only access to Pull requests and Contents. An organization may also have to approve the token."
	}
	return ""
}

// CheckToken reports a token GitHub does not accept. Being unable to ask is not
// a verdict on the token.
func CheckToken(ctx context.Context, token string) error {
	return newEnricher(token, nil).check(ctx)
}

func (e *enricher) check(ctx context.Context) error {
	var api *apiError
	if err := e.get(ctx, e.baseURL+"/user", &struct{}{}); errors.As(err, &api) && api.code == http.StatusUnauthorized {
		return err
	}
	return nil
}

func (e *enricher) get(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return &apiError{path: req.URL.Path, code: resp.StatusCode}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func extractLabels(labels []Label) []string {
	names := make([]string, len(labels))
	for i, l := range labels {
		names[i] = l.Name
	}
	return names
}
