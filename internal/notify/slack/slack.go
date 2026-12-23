// Package slack delivers blame alerts to a Slack channel.
package slack

import (
	"context"
	"fmt"
	"strings"

	slackapi "github.com/slack-go/slack"

	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/pkg/models"
)

// Notifier posts alerts to a Slack channel using the Slack Web API.
type Notifier struct {
	client   *slackapi.Client
	channel  string
	minScore float64
	buttons  bool
}

// New creates a Slack Notifier.
// minScore is the confidence below which a likely cause is not announced.
// buttons adds Confirm and Dismiss, which only work when Slack can reach the
// Interactions endpoint.
func New(botToken, channel string, minScore float64, buttons bool) *Notifier {
	return &Notifier{
		client:   slackapi.New(botToken),
		channel:  channel,
		minScore: minScore,
		buttons:  buttons,
	}
}

// Name implements notify.Notifier.
func (n *Notifier) Name() string { return "slack" }

// Send posts one alert to the channel.
func (n *Notifier) Send(ctx context.Context, a models.Alert) error {
	title, blocks := messageBlocks(notify.Describe(a))
	if a.Kind == models.AlertCause && a.Edge != nil && a.Spike != nil {
		if a.Edge.ConfidenceScore < n.minScore {
			return notify.ErrSkipped
		}
		title, blocks = n.causeBlocks(a)
	}
	if _, _, err := n.client.PostMessageContext(ctx, n.channel,
		// Slack shows this text in notifications, where blocks do not appear.
		slackapi.MsgOptionText(title, false),
		slackapi.MsgOptionBlocks(blocks...),
	); err != nil {
		return fmt.Errorf("slack: posting message: %w", err)
	}
	return nil
}

// messageBlocks lays out any alert that has no layout of its own.
func messageBlocks(m notify.Message) (string, []slackapi.Block) {
	section := func(text string) slackapi.Block {
		return slackapi.NewSectionBlock(slackapi.NewTextBlockObject("mrkdwn", text, false, false), nil, nil)
	}
	title := escape(m.Title)
	blocks := []slackapi.Block{section("*" + title + "*\n" + escape(m.Text))}
	var fields []*slackapi.TextBlockObject
	for _, f := range m.Facts {
		fields = append(fields, slackapi.NewTextBlockObject("mrkdwn", "*"+f.Label+"*\n"+escape(f.Value), false, false))
	}
	if len(fields) > 0 {
		blocks = append(blocks, slackapi.NewSectionBlock(nil, fields, nil))
	}
	if m.URL != "" {
		blocks = append(blocks, section(appLink(m.URL)))
	}
	return title, blocks
}

func appLink(u string) string { return "<" + escape(u) + "|Open in costblame>" }

// causeBlocks lays out a spike with its likely cause, and the review buttons.
func (n *Notifier) causeBlocks(a models.Alert) (string, []slackapi.Block) {
	top, anomaly, deploy := a.Edge, a.Spike, a.Edge.DeployEvent

	header := slackapi.NewSectionBlock(
		slackapi.NewTextBlockObject("mrkdwn",
			fmt.Sprintf(":rotating_light: *Cost spike detected: %s* (+%.1f%%)",
				escape(anomaly.Service), anomaly.DeltaPct), false, false),
		nil, nil,
	)

	var narrative string
	if top.Narrative != "" {
		narrative = top.Narrative
	} else {
		narrative = fmt.Sprintf("Cost increased %.1f%% on %s.",
			anomaly.DeltaPct, anomaly.PeriodStart.Format("Jan 2"))
	}

	body := slackapi.NewSectionBlock(
		slackapi.NewTextBlockObject("mrkdwn", escape(narrative), false, false),
		nil, nil,
	)

	var deployInfo string
	if deploy != nil {
		deployInfo = deployText(deploy, a.ChangeURL, top.ConfidenceScore)
	}

	fields := slackapi.NewSectionBlock(nil, []*slackapi.TextBlockObject{
		slackapi.NewTextBlockObject("mrkdwn", "*Service*\n"+escape(anomaly.Service), false, false),
		slackapi.NewTextBlockObject("mrkdwn",
			fmt.Sprintf("*Amount*\n$%.2f (was $%.2f)", anomaly.AmountUSD, anomaly.PrevAmountUSD),
			false, false),
		slackapi.NewTextBlockObject("mrkdwn", "*Period*\n"+anomaly.PeriodStart.Format("Jan 2 15:04 UTC"), false, false),
		slackapi.NewTextBlockObject("mrkdwn", "*Deployment*\n"+deployInfo, false, false),
	}, nil)

	blocks := []slackapi.Block{header, body, fields}
	if a.URL != "" {
		blocks = append(blocks, slackapi.NewSectionBlock(slackapi.NewTextBlockObject("mrkdwn", appLink(a.URL), false, false), nil, nil))
	}
	if n.buttons {
		blocks = append(blocks, slackapi.NewDividerBlock(), slackapi.NewActionBlock(actionsBlock,
			slackapi.NewButtonBlockElement(actionConfirm, top.ID.String(),
				slackapi.NewTextBlockObject("plain_text", "Confirm cause", false, false)).WithStyle(slackapi.StylePrimary),
			slackapi.NewButtonBlockElement(actionDismiss, top.ID.String(),
				slackapi.NewTextBlockObject("plain_text", "Not this one", false, false)),
		))
	}

	return fmt.Sprintf("Cost spike: %s (+%.1f%%)", escape(anomaly.Service), anomaly.DeltaPct), blocks
}

// deployText names the suspected change and links to it when its page is known.
func deployText(d *models.DeployEvent, changeURL string, score float64) string {
	ref := fmt.Sprintf("PR #%d", d.PRNumber)
	if d.PRNumber <= 0 {
		ref = "Commit " + escape(d.CommitSHA[:min(7, len(d.CommitSHA))])
	}
	if changeURL != "" {
		ref = "<" + escape(changeURL) + "|" + ref + ">"
	}
	out := "*" + ref + "*"
	if d.PRTitle != "" {
		out += " — " + escape(d.PRTitle)
	}
	out += "\n"
	if d.PRAuthor != "" {
		out += "*Author:* @" + escape(d.PRAuthor) + " | "
	}
	return out + fmt.Sprintf("*Confidence:* %.0f%%", score*100)
}

// escape keeps text from a pull request from being read as Slack markup, so a
// title cannot add a link of its own or notify the whole channel.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// Test checks the token and posts a short message to the channel, so a person
// setting this up sees right away that alerts will arrive. Errors carry Slack's
// own code (for example "not_in_channel").
func (n *Notifier) Test(ctx context.Context) error {
	if _, err := n.client.AuthTestContext(ctx); err != nil {
		return fmt.Errorf("slack: checking token: %w", err)
	}
	_, _, err := n.client.PostMessageContext(ctx, n.channel,
		slackapi.MsgOptionText(":white_check_mark: costblame is connected. Cost-spike alerts will appear here.", false))
	if err != nil {
		return fmt.Errorf("slack: posting test message: %w", err)
	}
	return nil
}
