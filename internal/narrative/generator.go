// Package narrative explains blame edges in a few sentences. Writer is what the
// rest of costblame uses: it asks an LLM Provider if one is set up, checks the
// reply, and falls back to a fixed sentence.
package narrative

import (
	"context"
	"errors"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/prem0x01/costblame/pkg/models"
)

// DefaultAnthropicModel is used when no model is configured.
const DefaultAnthropicModel = "claude-sonnet-4-6"

// maxTokens leaves room for models that think before they answer; the answer
// itself is a few sentences.
const maxTokens = 4000

// Generator is the Provider for the Anthropic API.
type Generator struct {
	client *anthropic.Client
	model  string
}

// New creates a Generator. An empty model means DefaultAnthropicModel.
func New(apiKey, model string, opts ...option.RequestOption) *Generator {
	if model == "" {
		model = DefaultAnthropicModel
	}
	client := anthropic.NewClient(append([]option.RequestOption{option.WithAPIKey(apiKey)}, opts...)...)
	return &Generator{client: client, model: model}
}

// Generate asks the model to explain the edge.
func (g *Generator) Generate(ctx context.Context, edge models.BlameEdge) (string, error) {
	system, user := BuildPrompt(edge)
	msg, err := g.client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     anthropic.F(anthropic.Model(g.model)),
		MaxTokens: anthropic.F(int64(maxTokens)),
		System:    anthropic.F([]anthropic.TextBlockParam{anthropic.NewTextBlock(system)}),
		Messages: anthropic.F([]anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(user)),
		}),
	})
	if err != nil {
		var api *anthropic.Error
		if errors.As(err, &api) {
			return "", &StatusError{Code: api.StatusCode, Msg: api.Error()}
		}
		return "", fmt.Errorf("asking Anthropic: %w", err)
	}
	switch string(msg.StopReason) {
	case "max_tokens":
		return "", errors.New("the AI ran out of room before finishing its reply")
	case "refusal":
		return "", errors.New("the AI declined to answer")
	}
	for _, block := range msg.Content {
		if block.Type == "text" {
			return block.Text, nil
		}
	}
	return "", errEmpty
}

// Template explains an edge with a fixed sentence.
func Template(edge models.BlameEdge) string {
	if edge.CostSnapshot == nil || edge.DeployEvent == nil {
		return ""
	}
	snap := edge.CostSnapshot
	deploy := edge.DeployEvent
	return fmt.Sprintf(
		"%s spend rose %.0f%% ($%.2f → $%.2f) on %s. "+
			"%s deployed %s and is the most likely cause, at %.0f%% confidence. "+
			"Review the change and roll it back if the increase was not intended.",
		snap.Service, snap.DeltaPct, snap.PrevAmountUSD, snap.AmountUSD,
		snap.PeriodStart.Format("Jan 2"),
		describeDeploy(deploy),
		deployTiming(snap.PeriodStart, deploy.OccurredAt),
		edge.ConfidenceScore*100,
	)
}

// describeDeploy names a deploy in a sentence without empty placeholders:
// `PR #847 ("Raise concurrency" by @alice)`, `PR #847`, or `Commit abc1234 to acme/payments`.
func describeDeploy(d *models.DeployEvent) string {
	var who string
	if d.PRAuthor != "" {
		who = " by @" + d.PRAuthor
	}
	switch {
	case d.PRNumber > 0 && d.PRTitle != "":
		return fmt.Sprintf("PR #%d (%q%s)", d.PRNumber, d.PRTitle, who)
	case d.PRNumber > 0:
		return fmt.Sprintf("PR #%d%s", d.PRNumber, who)
	}
	sha := d.CommitSHA
	if len(sha) > 7 {
		sha = sha[:7]
	}
	if sha == "" {
		sha = "unknown"
	}
	s := "Commit " + sha
	if d.Repository != "" {
		s += " to " + d.Repository
	}
	return s + who
}
