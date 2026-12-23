package models

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	commitSHA = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	scpRepo   = regexp.MustCompile(`^[\w.-]+@([\w.-]+):([^:]+)$`) // git@host:owner/repo
)

// ChangeURL is the page of the pull request that was deployed, or of the commit
// when no pull request is known. It is "" when there is no page to point at.
//
// The address comes from the stored webhook payload, so it is right for GitHub
// Enterprise and self-managed GitLab too. A payload is still outside input:
// only a plain http(s) repository address is used, without any credentials in
// it, and only a real commit ID is added to it.
func (d *DeployEvent) ChangeURL() string {
	if d == nil {
		return ""
	}
	var p struct {
		Repository struct { // GitHub
			HTMLURL string `json:"html_url"`
		} `json:"repository"`
		Project struct { // GitLab
			WebURL string `json:"web_url"`
		} `json:"project"`
	}
	switch d.Source {
	case DeploySourceGitHubActions, DeploySourceGitLabCI:
		if json.Unmarshal(d.RawPayload, &p) != nil {
			return ""
		}
	}

	switch d.Source {
	case DeploySourceGitHubActions:
		repo := repoPage(p.Repository.HTMLURL)
		if repo != "" && d.PRNumber > 0 {
			return repo + "/pull/" + strconv.Itoa(d.PRNumber)
		}
		return commitPage(repo, "/commit/", d.CommitSHA)
	case DeploySourceGitLabCI:
		repo := repoPage(p.Project.WebURL)
		if repo != "" && d.PRNumber > 0 {
			return repo + "/-/merge_requests/" + strconv.Itoa(d.PRNumber)
		}
		return commitPage(repo, "/-/commit/", d.CommitSHA)
	case DeploySourceArgoCD:
		// ArgoCD only knows the repository it syncs from. Whether that host is
		// GitHub or GitLab has to be read from its name.
		repo := repoPage(d.Repository)
		u, err := url.Parse(repo)
		if err != nil {
			return ""
		}
		switch host := strings.ToLower(u.Hostname()); {
		case strings.HasPrefix(host, "github."):
			return commitPage(repo, "/commit/", d.CommitSHA)
		case strings.HasPrefix(host, "gitlab."):
			return commitPage(repo, "/-/commit/", d.CommitSHA)
		}
	}
	return ""
}

// ChangeLabel names what ChangeURL opens.
func (d *DeployEvent) ChangeLabel() string {
	switch {
	case d == nil || d.PRNumber <= 0 || d.Source == DeploySourceArgoCD:
		return "commit"
	case d.Source == DeploySourceGitLabCI:
		return "merge request"
	default:
		return "PR"
	}
}

func commitPage(repo, path, sha string) string {
	if repo == "" || !commitSHA.MatchString(sha) {
		return ""
	}
	return repo + path + sha
}

// repoPage turns a repository address, in any form git accepts, into the
// address of its web page. It returns "" for anything else.
func repoPage(raw string) string {
	raw = strings.TrimSpace(raw)
	if m := scpRepo.FindStringSubmatch(raw); m != nil {
		raw = "ssh://" + m[1] + "/" + m[2]
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	out := url.URL{Scheme: strings.ToLower(u.Scheme), Host: u.Host}
	switch out.Scheme {
	case "http", "https":
	case "ssh":
		// The SSH port says nothing about the web page's.
		out.Scheme, out.Host = "https", u.Hostname()
	default:
		return ""
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(path, "/")
	if u.Hostname() == "" || len(parts) < 2 {
		return ""
	}
	for _, s := range parts {
		if s == "" || s == "." || s == ".." {
			return ""
		}
	}
	out.Path = "/" + path
	return out.String()
}
