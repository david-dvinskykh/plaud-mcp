package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type word struct {
	ID       string `json:"id"`
	Word     string `json:"word"`
	Replaced string `json:"replaced_word"`
	Language string `json:"language"`
	TermType string `json:"term_type"`
}

type addWordIn struct {
	Word     string `json:"word" jsonschema:"the correct spelling Plaud should use"`
	Heard    string `json:"instead_of,omitempty" jsonschema:"what Plaud writes by mistake; it will be replaced with word"`
	Language string `json:"language,omitempty" jsonschema:"language of the word, default en"`
}

type changeWordIn struct {
	ID       string  `json:"word_id" jsonschema:"id from plaud_list_vocabulary"`
	Word     string  `json:"word,omitempty" jsonschema:"new spelling; empty keeps the old one"`
	Heard    *string `json:"instead_of,omitempty" jsonschema:"new mistake to replace"`
	Language string  `json:"language,omitempty" jsonschema:"new language; empty keeps the old one"`
}

type wordsIn struct {
	IDs []string `json:"word_ids" jsonschema:"ids from plaud_list_vocabulary"`
}

type ruleIDIn struct {
	ID string `json:"rule_id" jsonschema:"rule id from plaud_list_rules"`
}

type ruleFields struct {
	Name           *string  `json:"name,omitempty" jsonschema:"rule name"`
	Enabled        *bool    `json:"enabled,omitempty" jsonschema:"whether the rule runs, default true"`
	Words          []string `json:"words,omitempty" jsonschema:"run only when the recording contains one of these words"`
	MinMinutes     *float64 `json:"min_minutes,omitempty" jsonschema:"shortest recording, default 0"`
	MaxMinutes     *float64 `json:"max_minutes,omitempty" jsonschema:"longest recording, default 180"`
	Template       *string  `json:"template_id,omitempty" jsonschema:"summary template"`
	TemplateType   *string  `json:"template_type,omitempty" jsonschema:"official, community or custom"`
	Language       *string  `json:"language,omitempty" jsonschema:"spoken language, default auto"`
	SummaryLang    *string  `json:"summary_language,omitempty" jsonschema:"language of the summary, default auto"`
	Model          *string  `json:"model,omitempty" jsonschema:"AI model, default auto"`
	Instruction    *string  `json:"instruction,omitempty" jsonschema:"extra wishes for the summary"`
	EmailTo        *string  `json:"email_to,omitempty" jsonschema:"send the result to this address after every matching recording; empty string turns email off"`
	WithSummary    *bool    `json:"email_summary,omitempty" jsonschema:"attach the summary to the email, default true"`
	WithTranscript *bool    `json:"email_transcript,omitempty" jsonschema:"attach the transcript to the email, default true"`
}

type changeRuleIn struct {
	ID string `json:"rule_id" jsonschema:"rule id from plaud_list_rules"`
	ruleFields
}

func setIf[T any](m obj, key string, v *T) {
	if v != nil {
		m[key] = *v
	}
}

func section(rule obj, key string) obj {
	m, ok := rule[key].(obj)
	if !ok {
		m = obj{}
		rule[key] = m
	}
	return m
}

// apply writes the given fields into a rule and leaves the rest alone.
func (f ruleFields) apply(rule obj) {
	setIf(rule, "name", f.Name)
	setIf(rule, "enabled", f.Enabled)
	cond := section(rule, "conditions")
	if f.Words != nil {
		cond["words"] = f.Words
	}
	if f.MinMinutes != nil {
		cond["duration_from_ms"] = int64(*f.MinMinutes * 60000)
	}
	if f.MaxMinutes != nil {
		cond["duration_to_ms"] = int64(*f.MaxMinutes * 60000)
	}
	then := section(rule, "then")
	setIf(then, "template_id", f.Template)
	setIf(then, "template_type", f.TemplateType)
	setIf(then, "language", f.Language)
	setIf(then, "summary_language", f.SummaryLang)
	setIf(then, "ai_model", f.Model)
	setIf(then, "custom_instruction", f.Instruction)
	mail := section(rule, "email")
	if f.EmailTo != nil {
		mail["to"], mail["enabled"] = *f.EmailTo, *f.EmailTo != ""
	}
	setIf(mail, "attach_summary", f.WithSummary)
	setIf(mail, "attach_transcript", f.WithTranscript)
}

func newRule() obj {
	return obj{
		"enabled": true,
		"conditions": obj{"words": []string{}, "duration_from_ms": 0, "duration_to_ms": 10800000,
			"scene_sources": nil, "recording_source": []string{"all"}},
		"then": obj{"template_id": "", "template_type": "", "language": "auto", "summary_language": "auto",
			"ai_model": "auto", "custom_instruction": ""},
		"email": obj{"enabled": false, "to": "", "attach_summary": true, "attach_transcript": true},
	}
}

func (s *Server) rules(ctx context.Context) (rules []obj, def json.RawMessage, err error) {
	var d struct {
		KVs struct {
			Autoflow struct {
				Rules []obj `json:"rules"`
			} `json:"autoflow"`
			AutoRule json.RawMessage `json:"auto_rule"`
		} `json:"kvs"`
	}
	err = s.c.get(ctx, "/user-app/profile/workspace/me", url.Values{"fields": {"autoflow", "auto_rule"}}, &d)
	return d.KVs.Autoflow.Rules, d.KVs.AutoRule, err
}

func (s *Server) words(ctx context.Context) ([]word, error) {
	var d struct {
		Items []word `json:"items"`
	}
	err := s.c.get(ctx, v4+"/hotwords/list", nil, &d)
	return d.Items, err
}

func (s *Server) registerSettings(srv *mcp.Server) {
	s.registerTemplates(srv)

	tool(srv, "plaud_list_vocabulary", "List the custom words Plaud uses to spell names and terms.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			var out json.RawMessage
			err := s.c.get(ctx, v4+"/hotwords/list", nil, &out)
			return out, err
		})
	tool(srv, "plaud_add_word", "Add a word to the custom vocabulary.", adding,
		func(ctx context.Context, in addWordIn) (any, error) {
			if err := need("word", in.Word); err != nil {
				return nil, err
			}
			var out json.RawMessage
			err := s.c.post(ctx, v4+"/hotwords/add", obj{"items": []obj{
				{"word": in.Word, "replaced_word": in.Heard, "language": or(in.Language, "en")}}}, &out)
			return done(out, err)
		})
	tool(srv, "plaud_update_word", "Change a word in the custom vocabulary.", changing,
		func(ctx context.Context, in changeWordIn) (any, error) {
			if err := needID("word_id", in.ID); err != nil {
				return nil, err
			}
			list, err := s.words(ctx)
			if err != nil {
				return nil, err
			}
			for _, w := range list {
				if w.ID != in.ID {
					continue
				}
				if in.Heard != nil {
					w.Replaced = *in.Heard
				}
				var out json.RawMessage
				err := s.c.call(ctx, http.MethodPatch, v4+"/hotwords/update/"+in.ID, obj{"word": or(in.Word, w.Word),
					"replaced_word": w.Replaced, "language": or(in.Language, w.Language), "term_type": w.TermType}, &out)
				return done(out, err)
			}
			return nil, errors.New("the vocabulary has no word with this id")
		})
	tool(srv, "plaud_delete_words", "Delete words from the custom vocabulary.", changing,
		func(ctx context.Context, in wordsIn) (any, error) {
			if len(in.IDs) == 0 {
				return nil, errors.New("give at least one word id")
			}
			var out json.RawMessage
			err := s.c.post(ctx, v4+"/hotwords/delete", obj{"ids": in.IDs}, &out)
			return done(out, err)
		})

	tool(srv, "plaud_list_speakers", "List the speaker names Plaud knows.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			var out json.RawMessage
			err := s.c.get(ctx, v4+"/speaker/names", url.Values{"limit": {"500"}}, &out)
			return out, err
		})

	tool(srv, "plaud_list_rules", "List AutoFlow rules, which process new recordings by themselves, and the default rule.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			rules, def, err := s.rules(ctx)
			if err != nil {
				return nil, err
			}
			if rules == nil {
				rules = []obj{}
			}
			out := obj{"rules": rules}
			if len(def) > 0 {
				out["default_rule"] = def
			}
			return out, nil
		})
	tool(srv, "plaud_create_rule", "Create an AutoFlow rule for new recordings. With email_to, Plaud emails every matching recording to that address by itself.", adding,
		func(ctx context.Context, in ruleFields) (any, error) {
			if in.Name == nil || need("name", *in.Name) != nil {
				return nil, errors.New("name must not be empty")
			}
			rule := newRule()
			in.apply(rule)
			var out json.RawMessage
			err := s.c.post(ctx, v4+"/autoflow/rules", rule, &out)
			return done(out, err)
		})
	tool(srv, "plaud_update_rule", "Change an AutoFlow rule. Fields that are left out keep their value.", changing,
		func(ctx context.Context, in changeRuleIn) (any, error) {
			if err := needID("rule_id", in.ID); err != nil {
				return nil, err
			}
			rules, _, err := s.rules(ctx)
			if err != nil {
				return nil, err
			}
			for _, r := range rules {
				if r["id"] == in.ID {
					in.apply(r)
					var out json.RawMessage
					err := s.c.call(ctx, http.MethodPut, v4+"/autoflow/rules/"+in.ID, r, &out)
					return done(out, err)
				}
			}
			return nil, errors.New("there is no rule with this id")
		})
	tool(srv, "plaud_delete_rule", "Delete an AutoFlow rule for good.", changing,
		func(ctx context.Context, in ruleIDIn) (any, error) {
			if err := needID("rule_id", in.ID); err != nil {
				return nil, err
			}
			return done(nil, s.c.call(ctx, http.MethodDelete, v4+"/autoflow/rules/"+in.ID, nil, nil))
		})

	tool(srv, "plaud_account", "Show the plan's remaining credits, transcription state and connected Plaud devices.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			return s.collect(ctx, map[string]string{
				"credits":       "/mem-app/v4/credits/overview",
				"transcription": "/ai/trans-status",
				"devices":       "/device-app/device/list",
			})
		})
	tool(srv, "plaud_options", "List the AI models and languages that transcription and summaries accept.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			return s.collect(ctx, map[string]string{
				"models":    "/summary/v4/models/config?language=en",
				"languages": "/others/language_list",
			})
		})
}

// collect reads several endpoints and keeps what worked.
func (s *Server) collect(ctx context.Context, paths map[string]string) (any, error) {
	out := obj{}
	var last error
	for k, p := range paths {
		var v json.RawMessage
		if err := s.c.get(ctx, p, nil, &v); err != nil {
			out[k] = obj{"error": err.Error()}
			last = err
			continue
		}
		out[k] = v
	}
	for _, v := range out {
		if _, failed := v.(obj); !failed {
			return out, nil
		}
	}
	return nil, last
}
