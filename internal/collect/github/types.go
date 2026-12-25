package github

import "time"

// WorkflowRunPayload is the GitHub webhook payload for the `workflow_run` event.
type WorkflowRunPayload struct {
	Action      string      `json:"action"`
	WorkflowRun WorkflowRun `json:"workflow_run"`
	Repository  Repository  `json:"repository"`
}

type WorkflowRun struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// Path is the workflow file, e.g. ".github/workflows/deploy.yml" (sometimes
	// suffixed "@refs/heads/main"). Unlike Name it is stable across renames.
	Path string `json:"path"`
	// Event is what triggered the run: push, schedule, pull_request, ...
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HeadBranch string    `json:"head_branch"`
	HeadSHA    string    `json:"head_sha"`
	UpdatedAt  time.Time `json:"updated_at"`
	HTMLURL    string    `json:"html_url"`
}

// DeploymentStatusPayload is the webhook payload for the `deployment_status`
// event, which GitHub emits when a deployment changes state.
type DeploymentStatusPayload struct {
	DeploymentStatus struct {
		State     string    `json:"state"`
		CreatedAt time.Time `json:"created_at"`
	} `json:"deployment_status"`
	Deployment struct {
		SHA         string `json:"sha"`
		Ref         string `json:"ref"` // may be a branch, a tag, or a SHA
		Environment string `json:"environment"`
	} `json:"deployment"`
	Repository Repository `json:"repository"`
}

type Repository struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

// PullRequest is the GitHub REST API response for a single PR.
type PullRequest struct {
	Number   int        `json:"number"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	User     User       `json:"user"`
	Labels   []Label    `json:"labels"`
	MergedAt *time.Time `json:"merged_at"`
	Head     Ref        `json:"head"`
	Base     Ref        `json:"base"`
}

type User struct {
	Login string `json:"login"`
}

type Label struct {
	Name string `json:"name"`
}

type Ref struct {
	Ref  string     `json:"ref"`
	SHA  string     `json:"sha"`
	Repo Repository `json:"repo"`
}

// Commit is the GitHub REST API response for a single commit.
type Commit struct {
	Author *User `json:"author"` // null when the email belongs to no GitHub account
	Commit struct {
		Author struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
	Files []File `json:"files"`
}

// File is one entry in a list of changed files from GitHub's REST API.
type File struct {
	Filename string `json:"filename"`
	Status   string `json:"status"` // added, removed, modified, renamed
}

// Team is a GitHub organization team entry.
type Team struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
}
