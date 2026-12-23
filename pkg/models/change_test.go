package models

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChangeURL(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	gh := func(u string) string { return `{"repository":{"html_url":"` + u + `"}}` }
	gl := func(u string) string { return `{"project":{"web_url":"` + u + `"}}` }
	tests := []struct {
		name string
		d    DeployEvent
		raw  string
		want string
	}{
		{"github pr", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 12, CommitSHA: sha}, gh("https://github.com/acme/api"), "https://github.com/acme/api/pull/12"},
		{"github commit", DeployEvent{Source: DeploySourceGitHubActions, CommitSHA: sha}, gh("https://github.com/acme/api"), "https://github.com/acme/api/commit/" + sha},
		{"github enterprise", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 3}, gh("https://git.corp.example:8443/acme/api"), "https://git.corp.example:8443/acme/api/pull/3"},
		{"gitlab mr in a subgroup", DeployEvent{Source: DeploySourceGitLabCI, PRNumber: 5}, gl("https://gitlab.com/acme/team/api"), "https://gitlab.com/acme/team/api/-/merge_requests/5"},
		{"self-managed gitlab commit", DeployEvent{Source: DeploySourceGitLabCI, CommitSHA: sha}, gl("http://code.lan/acme/api"), "http://code.lan/acme/api/-/commit/" + sha},
		{"argocd https", DeployEvent{Source: DeploySourceArgoCD, Repository: "https://github.com/acme/infra.git", CommitSHA: sha}, "", "https://github.com/acme/infra/commit/" + sha},
		{"argocd scp", DeployEvent{Source: DeploySourceArgoCD, Repository: "git@gitlab.com:acme/infra.git", CommitSHA: sha}, "", "https://gitlab.com/acme/infra/-/commit/" + sha},
		{"argocd ssh drops the port", DeployEvent{Source: DeploySourceArgoCD, Repository: "ssh://git@github.corp.example:2222/acme/infra", CommitSHA: sha}, "", "https://github.corp.example/acme/infra/commit/" + sha},
		{"argocd drops credentials", DeployEvent{Source: DeploySourceArgoCD, Repository: "https://bot:s3cret@github.com/acme/infra", CommitSHA: sha}, "", "https://github.com/acme/infra/commit/" + sha},
		{"argocd unknown host", DeployEvent{Source: DeploySourceArgoCD, Repository: "https://git.example.com/acme/infra", CommitSHA: sha}, "", ""},
		{"argocd lookalike host", DeployEvent{Source: DeploySourceArgoCD, Repository: "https://notgithub.com/acme/infra", CommitSHA: sha}, "", ""},
		{"argocd helm chart version", DeployEvent{Source: DeploySourceArgoCD, Repository: "https://github.com/acme/charts", CommitSHA: "1.2.3"}, "", ""},
		{"demo has no payload", DeployEvent{Source: DeploySourceGitHubActions, Repository: "acme/api", PRNumber: 12, CommitSHA: sha}, "", ""},
		{"empty payload", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 12}, "{}", ""},
		{"script address", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 12}, gh("javascript:alert(1)//acme/api"), ""},
		{"no host", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 12}, gh("https:///acme/api"), ""},
		{"path tricks", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 12}, gh("https://github.com/acme/../evil"), ""},
		{"query is dropped", DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 12}, gh("https://github.com/acme/api?x=1#y"), "https://github.com/acme/api/pull/12"},
		{"commit is not a commit", DeployEvent{Source: DeploySourceGitHubActions, CommitSHA: "../../evil"}, gh("https://github.com/acme/api"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.d.RawPayload = json.RawMessage(tt.raw)
			if got := tt.d.ChangeURL(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
	if (*DeployEvent)(nil).ChangeURL() != "" {
		t.Error("no deploy, no link")
	}
	// Slack ends a link at | or >, so neither may survive in an address.
	d := DeployEvent{Source: DeploySourceGitHubActions, PRNumber: 1, RawPayload: json.RawMessage(gh("https://github.com/acme/a|b>c"))}
	if got := d.ChangeURL(); strings.ContainsAny(got, "|<>\"") {
		t.Errorf("unsafe characters in %q", got)
	}
}
