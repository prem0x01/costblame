package slack

import (
	"strings"
	"testing"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestDeployText(t *testing.T) {
	d := &models.DeployEvent{
		Source: models.DeploySourceGitHubActions, PRNumber: 7, PRTitle: "Raise <!channel> & <https://evil.example|limits>", PRAuthor: "alice",
		CommitSHA: "0123456789abcdef", RawPayload: []byte(`{"repository":{"html_url":"https://github.com/acme/api"}}`),
	}
	want := "*<https://github.com/acme/api/pull/7|PR #7>* — Raise &lt;!channel&gt; &amp; &lt;https://evil.example|limits&gt;\n*Author:* @alice | *Confidence:* 80%"
	if got := deployText(d, 0.8); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	d.PRNumber, d.PRTitle, d.PRAuthor = 0, "", ""
	if got := deployText(d, 0.8); got != "*<https://github.com/acme/api/commit/0123456789abcdef|Commit 0123456>*\n*Confidence:* 80%" {
		t.Errorf("without a pull request the alert should name the commit: %s", got)
	}
	d.RawPayload = nil
	if got := deployText(d, 0.8); strings.Contains(got, "<") {
		t.Errorf("no page, no link: %s", got)
	}
}
