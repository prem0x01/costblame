package slack

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/pkg/models"
)

func TestDeployText(t *testing.T) {
	d := &models.DeployEvent{
		Source: models.DeploySourceGitHubActions, PRNumber: 7, PRTitle: "Raise <!channel> & <https://evil.example|limits>", PRAuthor: "alice",
		CommitSHA: "0123456789abcdef", RawPayload: []byte(`{"repository":{"html_url":"https://github.com/acme/api"}}`),
	}
	want := "*<https://github.com/acme/api/pull/7|PR #7>* — Raise &lt;!channel&gt; &amp; &lt;https://evil.example|limits&gt;\n*Author:* @alice | *Confidence:* 80%"
	if got := deployText(d, d.ChangeURL(), 0.8); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	d.PRNumber, d.PRTitle, d.PRAuthor = 0, "", ""
	if got := deployText(d, d.ChangeURL(), 0.8); got != "*<https://github.com/acme/api/commit/0123456789abcdef|Commit 0123456>*\n*Confidence:* 80%" {
		t.Errorf("without a pull request the alert should name the commit: %s", got)
	}
	d.RawPayload = nil
	if got := deployText(d, d.ChangeURL(), 0.8); strings.Contains(got, "<") {
		t.Errorf("no page, no link: %s", got)
	}
}

// Every kind of alert carries text from outside, which must not become markup.
func TestMessageBlocks_Escapes(t *testing.T) {
	title, blocks := messageBlocks(notify.Message{Title: "Spike: <!channel>", Text: "a & b", Facts: []notify.Fact{{Label: "Reason", Value: "<https://evil.example|ok>"}}, URL: "https://cb.example.com/x"})
	raw, _ := json.Marshal(blocks)
	var out string
	for _, r := range []struct{ esc, ch string }{{`\u003c`, "<"}, {`\u003e`, ">"}, {`\u0026`, "&"}} {
		raw = []byte(strings.ReplaceAll(string(raw), r.esc, r.ch))
	}
	out = title + string(raw)
	if strings.Contains(out, "<!channel>") || strings.Contains(out, "<https://evil.example") || !strings.Contains(out, "<https://cb.example.com/x|Open in costblame>") {
		t.Errorf("got %s", out)
	}
}
