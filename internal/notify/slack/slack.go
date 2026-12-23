// Package slack delivers blame alerts to a Slack channel.
package slack

import (
	"context"
	"fmt"
	"strings"

	slackapi "github.com/slack-go/slack"

	"github.com/prem0x01/costblame/pkg/models"
)

// Notifier posts blame graph alerts to a Slack channel using the Slack Web API.
type Notifier struct {
	client   *slackapi.Client
	channel  string
	minScore float64
	buttons  bool
}

// New creates a Slack Notifier.
// minScore is the confidence threshold below which alerts are suppressed.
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

// Send posts a formatted blame alert. It is a no-op when the top blame confidence
// is below the configured minimum or when the graph has no edges.
func (n *Notifier) Send(ctx context.Context, graph models.BlameGraph) error {
	if graph.TopBlame == nil || graph.TopBlame.ConfidenceScore < n.minScore {
		return nil
	}

	top := graph.TopBlame
	anomaly := graph.Anomaly
	deploy := top.DeployEvent

	header := slackapi.NewSectionBlock(
		slackapi.NewTextBlockObject("mrkdwn",
			fmt.Sprintf(":rotating_light: *Cost spike detected: %s* (+%.1f%%)",
				anomaly.Service, anomaly.DeltaPct), false, false),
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
		deployInfo = deployText(deploy, top.ConfidenceScore)
	}

	fields := slackapi.NewSectionBlock(nil, []*slackapi.TextBlockObject{
		slackapi.NewTextBlockObject("mrkdwn", "*Service*\n"+anomaly.Service, false, false),
		slackapi.NewTextBlockObject("mrkdwn",
			fmt.Sprintf("*Amount*\n$%.2f (was $%.2f)", anomaly.AmountUSD, anomaly.PrevAmountUSD),
			false, false),
		slackapi.NewTextBlockObject("mrkdwn", "*Period*\n"+anomaly.PeriodStart.Format("Jan 2 15:04 UTC"), false, false),
		slackapi.NewTextBlockObject("mrkdwn", "*Deployment*\n"+deployInfo, false, false),
	}, nil)

	blocks := []slackapi.Block{header, body, fields}
	if n.buttons {
		blocks = append(blocks, slackapi.NewDividerBlock(), slackapi.NewActionBlock(actionsBlock,
			slackapi.NewButtonBlockElement(actionConfirm, top.ID.String(),
				slackapi.NewTextBlockObject("plain_text", "Confirm cause", false, false)).WithStyle(slackapi.StylePrimary),
			slackapi.NewButtonBlockElement(actionDismiss, top.ID.String(),
				slackapi.NewTextBlockObject("plain_text", "Not this one", false, false)),
		))
	}

	_, _, err := n.client.PostMessageContext(ctx, n.channel,
		// Slack shows this text in notifications, where blocks do not appear.
		slackapi.MsgOptionText(fmt.Sprintf("Cost spike: %s (+%.1f%%)", escape(anomaly.Service), anomaly.DeltaPct), false),
		slackapi.MsgOptionBlocks(blocks...),
	)
	if err != nil {
		return fmt.Errorf("slack: posting message: %w", err)
	}

	return nil
}

// deployText names the suspected change and links to it when its page is known.
func deployText(d *models.DeployEvent, score float64) string {
	ref := fmt.Sprintf("PR #%d", d.PRNumber)
	if d.PRNumber <= 0 {
		ref = "Commit " + escape(d.CommitSHA[:min(7, len(d.CommitSHA))])
	}
	if u := d.ChangeURL(); u != "" {
		ref = "<" + escape(u) + "|" + ref + ">"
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
