package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/config"
)

// Field describes one setting inside a section.
type Field struct {
	Name string
	// Secret values are encrypted at rest and never shown again, except those
	// also marked Reveal.
	Secret bool
	// Reveal lets an administrator see a secret again. Only for shared secrets
	// the user must paste into another system (a webhook secret).
	Reveal bool
}

// Schemas lists the fields of every section the setup UI manages.
var Schemas = map[string][]Field{
	config.SecAWS: {{Name: "region"}, {Name: "access_key_id", Secret: true},
		{Name: "secret_access_key", Secret: true}},
	config.SecGitHub: {{Name: "webhook_secret", Secret: true, Reveal: true}, {Name: "token", Secret: true}, {Name: "deploy_workflows"}},
	config.SecGitLab: {{Name: "webhook_secret", Secret: true, Reveal: true}, {Name: "token", Secret: true}, {Name: "base_url"}},
	config.SecArgoCD: {{Name: "token", Secret: true, Reveal: true}},
	config.SecLLM:    {{Name: "provider"}, {Name: "api_key", Secret: true}, {Name: "model"}, {Name: "base_url"}},
	config.SecSlack:  {{Name: "bot_token", Secret: true}, {Name: "signing_secret", Secret: true}, {Name: "channel"}, {Name: "min_confidence"}},
	config.SecEmail: {{Name: "host"}, {Name: "port"}, {Name: "security"}, {Name: "username"}, {Name: "password", Secret: true},
		{Name: "from"}, {Name: "to"}},
	config.SecAlerts: {{Name: "unexplained"}, {Name: "min_extra_usd"}, {Name: "spike_over"}, {Name: "check_failed"}, {Name: "weekly"}, {Name: "public_url"}},
}

const maxValueLen = 4096

// Store is where sections are persisted.
type Store interface {
	GetSettings(ctx context.Context, section string) (data string, found bool, err error)
	PutSettings(ctx context.Context, section, data, updatedBy string, at time.Time) error
	DeleteSettings(ctx context.Context, section string) error
}

// Service reads and writes sections, encrypting secrets.
type Service struct {
	store Store
	box   *Box
	now   func() time.Time
}

// NewService builds a Service.
func NewService(store Store, box *Box) *Service {
	return &Service{store: store, box: box, now: func() time.Time { return time.Now().UTC() }}
}

// Section is one section's values, decrypted, for the runtime to use.
type Section struct {
	Exists bool
	Values map[string]string
	// Unreadable names secrets that are stored but cannot be decrypted (the key
	// changed). They are absent from Values; the UI asks for them again.
	Unreadable []string
}

func field(section, name string) (Field, bool) {
	for _, f := range Schemas[section] {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

func aad(section, name string) string { return section + "." + name }

func (s *Service) raw(ctx context.Context, section string) (map[string]string, bool, error) {
	if _, ok := Schemas[section]; !ok {
		return nil, false, fmt.Errorf("unknown settings section %q", section)
	}
	data, found, err := s.store.GetSettings(ctx, section)
	if err != nil || !found {
		return nil, false, err
	}
	m := map[string]string{}
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return nil, false, fmt.Errorf("settings %s: %w", section, err)
	}
	return m, true, nil
}

// Get returns a section with its secrets decrypted.
func (s *Service) Get(ctx context.Context, section string) (Section, error) {
	m, found, err := s.raw(ctx, section)
	if err != nil || !found {
		return Section{}, err
	}
	out := Section{Exists: true, Values: map[string]string{}}
	for name, v := range m {
		f, ok := field(section, name)
		if !ok || v == "" {
			continue
		}
		if !f.Secret {
			out.Values[name] = v
			continue
		}
		plain, err := s.box.Open(aad(section, name), v)
		if err != nil {
			out.Unreadable = append(out.Unreadable, name)
			continue
		}
		out.Values[name] = plain
	}
	return out, nil
}

// View is a section as the UI may show it.
type View struct {
	Exists bool
	// Values holds non-secret fields and revealable secrets.
	Values map[string]string
	// SecretSet says which secret fields have a stored value.
	SecretSet map[string]bool
	// Unreadable names stored secrets that need to be entered again.
	Unreadable map[string]bool
}

// View returns what the UI may display: never an ordinary secret's value.
func (s *Service) View(ctx context.Context, section string) (View, error) {
	sec, err := s.Get(ctx, section)
	v := View{Exists: sec.Exists, Values: map[string]string{}, SecretSet: map[string]bool{}, Unreadable: map[string]bool{}}
	if err != nil {
		return v, err
	}
	for _, name := range sec.Unreadable {
		v.Unreadable[name] = true
	}
	for name, val := range sec.Values {
		f, _ := field(section, name)
		switch {
		case !f.Secret || f.Reveal:
			v.Values[name] = val
			v.SecretSet[name] = f.Secret
		default:
			v.SecretSet[name] = true
		}
	}
	return v, nil
}

// Save merges in into the stored section. Unknown fields are ignored. A blank
// secret keeps the stored one (the UI never shows secrets, so a blank box means
// "unchanged"); a blank ordinary field clears it.
func (s *Service) Save(ctx context.Context, section string, in map[string]string, actor string) error {
	return s.save(ctx, section, in, actor, true)
}

// Replace is Save without keeping anything stored before: a secret left blank is
// forgotten. Use it when the section now points somewhere the old one must not go.
func (s *Service) Replace(ctx context.Context, section string, in map[string]string, actor string) error {
	return s.save(ctx, section, in, actor, false)
}

func (s *Service) save(ctx context.Context, section string, in map[string]string, actor string, keep bool) error {
	cur, _, err := s.raw(ctx, section)
	if err != nil {
		return err
	}
	if !keep {
		cur = nil
	}
	out := map[string]string{}
	for _, f := range Schemas[section] {
		val, given := in[f.Name]
		val = strings.TrimSpace(val)
		if len(val) > maxValueLen {
			return fmt.Errorf("%s is too long", f.Name)
		}
		switch {
		case f.Secret && (!given || val == ""):
			if old := cur[f.Name]; old != "" {
				if _, err := s.box.Open(aad(section, f.Name), old); err == nil { // keep only a readable one
					out[f.Name] = old
				}
			}
		case f.Secret:
			sealed, err := s.box.Seal(aad(section, f.Name), val)
			if err != nil {
				return err
			}
			out[f.Name] = sealed
		case !given:
			if old := cur[f.Name]; old != "" {
				out[f.Name] = old
			}
		case val != "":
			out[f.Name] = val
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return s.store.PutSettings(ctx, section, string(data), actor, s.now())
}

// Delete removes a section ("disconnect").
func (s *Service) Delete(ctx context.Context, section string) error {
	if _, ok := Schemas[section]; !ok {
		return errors.New("unknown settings section")
	}
	return s.store.DeleteSettings(ctx, section)
}

// Overlay fills cfg from the stored sections, skipping any section the config
// file or environment already set (cfg.External). It returns the sections whose
// stored secrets could not be decrypted.
func (s *Service) Overlay(ctx context.Context, cfg *config.Config) (unreadable map[string][]string, err error) {
	unreadable = map[string][]string{}
	get := func(sec string) (map[string]string, bool, error) {
		if cfg.External[sec] {
			return nil, false, nil
		}
		got, err := s.Get(ctx, sec)
		if len(got.Unreadable) > 0 {
			unreadable[sec] = got.Unreadable
		}
		return got.Values, got.Exists, err
	}

	if v, ok, err := get(config.SecAWS); err != nil {
		return nil, err
	} else if ok {
		cfg.Cost.Provider = "aws"
		setIf(&cfg.Cost.AWS.Region, v["region"])
		cfg.Cost.AWS.AccessKeyID, cfg.Cost.AWS.SecretAccessKey = v["access_key_id"], v["secret_access_key"]
	}
	if v, ok, err := get(config.SecGitHub); err != nil {
		return nil, err
	} else if ok {
		cfg.Sources.GitHub.WebhookSecret, cfg.Sources.GitHub.Token = v["webhook_secret"], v["token"]
		cfg.Sources.GitHub.DeployWorkflows = splitList(v["deploy_workflows"])
	}
	if v, ok, err := get(config.SecGitLab); err != nil {
		return nil, err
	} else if ok {
		cfg.Sources.GitLab.WebhookSecret, cfg.Sources.GitLab.Token = v["webhook_secret"], v["token"]
		setIf(&cfg.Sources.GitLab.BaseURL, v["base_url"])
	}
	if v, ok, err := get(config.SecArgoCD); err != nil {
		return nil, err
	} else if ok {
		cfg.Sources.ArgoCD.Token = v["token"]
		cfg.Sources.ArgoCD.Enabled = v["token"] != ""
	}
	if v, ok, err := get(config.SecLLM); err != nil {
		return nil, err
	} else if ok {
		cfg.LLM.Provider, cfg.LLM.APIKey, cfg.LLM.Model, cfg.LLM.BaseURL = v["provider"], v["api_key"], v["model"], v["base_url"]
	}
	if v, ok, err := get(config.SecSlack); err != nil {
		return nil, err
	} else if ok {
		cfg.Notify.Slack.BotToken, cfg.Notify.Slack.Channel = v["bot_token"], v["channel"]
		cfg.Notify.Slack.SigningSecret = v["signing_secret"]
		if f, err := strconv.ParseFloat(v["min_confidence"], 64); err == nil && f > 0 && f <= 1 {
			cfg.Notify.Slack.MinConfidence = f
		}
	}
	if v, ok, err := get(config.SecEmail); err != nil {
		return nil, err
	} else if ok {
		e := config.EmailConfig{Host: v["host"], Port: 587, Security: v["security"], Username: v["username"],
			Password: v["password"], From: v["from"], To: splitList(v["to"])}
		if p, err := strconv.Atoi(v["port"]); err == nil {
			e.Port = p
		}
		cfg.Notify.Email = e
	}
	if v, ok, err := get(config.SecAlerts); err != nil {
		return nil, err
	} else if ok {
		r := config.AlertRules{Unexplained: v["unexplained"] == "on", SpikeOver: v["spike_over"] == "on", CheckFailed: v["check_failed"] == "on", Weekly: v["weekly"] == "on",
			MinExtraUSD: cfg.Notify.Rules.MinExtraUSD}
		if f, err := strconv.ParseFloat(v["min_extra_usd"], 64); err == nil && f >= 0 {
			r.MinExtraUSD = f
		}
		cfg.Notify.Rules = r
	}
	// The address has its own config key, so it applies even when the rules are
	// set by the config file.
	if cfg.Server.PublicURL == "" {
		got, err := s.Get(ctx, config.SecAlerts)
		if err != nil {
			return nil, err
		}
		cfg.Server.PublicURL = got.Values["public_url"]
	}
	return unreadable, nil
}

func setIf(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
