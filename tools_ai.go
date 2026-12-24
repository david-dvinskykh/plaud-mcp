package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type summaryOptions struct {
	Template     string `json:"template_id,omitempty" jsonschema:"template from plaud_list_templates or plaud_search_templates; empty lets Plaud choose"`
	TemplateType string `json:"template_type,omitempty" jsonschema:"official, community or custom (your own); needed with template_id"`
	Language     string `json:"summary_language,omitempty" jsonschema:"language of the result, e.g. ru or en; default auto"`
	Model        string `json:"model,omitempty" jsonschema:"AI model from plaud_options; default auto"`
	Instruction  string `json:"instruction,omitempty" jsonschema:"extra wishes for the result; only without a template"`
}

func (o summaryOptions) body() (obj, error) {
	b := obj{"summary_language": or(o.Language, "auto"), "summary_ai_model": or(o.Model, "auto")}
	if o.Template != "" {
		switch o.TemplateType {
		case "official", "community", "custom":
		default:
			return nil, errors.New("template_type must be official, community or custom")
		}
		if o.Instruction != "" {
			return nil, errors.New("give either a template or an instruction")
		}
		b["template_id"], b["template_type"] = o.Template, o.TemplateType
	}
	if o.Instruction != "" {
		b["custom_instruction"] = o.Instruction
	}
	return b, nil
}

type transcribeIn struct {
	ID     string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Speech string `json:"language,omitempty" jsonschema:"spoken language, e.g. ru; default auto"`
	Redo   bool   `json:"redo,omitempty" jsonschema:"true to transcribe again; this discards edits and speaker names"`
	Detail string `json:"detail,omitempty" jsonschema:"length of the summary: low, medium (default) or high"`
	summaryOptions
}

type summarizeIn struct {
	ID     string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Detail string `json:"detail,omitempty" jsonschema:"length of the summary: low, medium (default) or high"`
	summaryOptions
}

type noteIn struct {
	ID   string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Name string `json:"name" jsonschema:"title of the note, usually the template's name"`
	summaryOptions
}

type taskIn struct {
	ID   string `json:"task_id" jsonschema:"task id from another tool"`
	Wait int    `json:"wait_seconds,omitempty" jsonschema:"wait up to this long for the end, 0-50; default 0"`
}

func (s *Server) registerAI(srv *mcp.Server) {
	tool(srv, "plaud_transcribe", "Transcribe a recording and write its summary. Uses transcription minutes of the plan. Refuses when a transcript exists, unless redo is true.", changing, s.transcribe)
	tool(srv, "plaud_summarize", "Write the main summary again, with a template, model, language or instruction. Replaces the current summary with its edits.", changing, s.summarize)
	tool(srv, "plaud_add_note", "Write one more AI note about a recording, from a template or an instruction. The main summary stays.", adding, s.addNote)
	tool(srv, "plaud_task_status", "Check a background job started by another tool.", readOnly, s.taskStatus)
}

func checkDetail(v string) (string, error) {
	switch v {
	case "":
		return "medium", nil
	case "low", "medium", "high":
		return v, nil
	}
	return "", errors.New("detail must be low, medium or high")
}

func (s *Server) transcribe(ctx context.Context, in transcribeIn) (any, error) {
	level, err := checkDetail(in.Detail)
	if err != nil {
		return nil, err
	}
	body, err := in.body()
	if err != nil {
		return nil, err
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if len(d.Task.Running) > 0 {
		return nil, errors.New("Plaud is already working on this recording")
	}
	if d.ready(transcriptObject) && !in.Redo {
		return nil, errors.New("this recording already has a transcript; use plaud_summarize for a new summary, or redo to discard the transcript with its edits")
	}
	body["file_id"], body["summary_verbosity"], body["language"], body["force_reload"] = in.ID, level, or(in.Speech, "auto"), in.Redo
	return s.job(ctx, "/tasks/trans-sum", body)
}

// readyFor checks that a transcript exists and says whether it is polished.
func (s *Server) readyFor(ctx context.Context, id string) (*detail, error) {
	d, err := s.c.detail(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(d.Task.Running) > 0 {
		return nil, errors.New("Plaud is already working on this recording")
	}
	if !d.ready(transcriptObject) {
		return nil, errors.New("this recording has no transcript yet; start with plaud_transcribe")
	}
	return d, nil
}

func (s *Server) summarize(ctx context.Context, in summarizeIn) (any, error) {
	level, err := checkDetail(in.Detail)
	if err != nil {
		return nil, err
	}
	body, err := in.body()
	if err != nil {
		return nil, err
	}
	d, err := s.readyFor(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	body["file_id"], body["summary_verbosity"], body["use_polished_transcript"] = in.ID, level, d.ready(polishedObject)
	path := "/tasks/summary"
	if d.ready(summaryObject) {
		path = "/tasks/summary-change-retry"
	}
	return s.job(ctx, path, body)
}

func (s *Server) addNote(ctx context.Context, in noteIn) (any, error) {
	if err := need("name", in.Name); err != nil {
		return nil, err
	}
	body, err := in.body()
	if err != nil {
		return nil, err
	}
	d, err := s.readyFor(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	body["file_id"], body["template_name"], body["use_polished_transcript"] = in.ID, in.Name, d.ready(polishedObject)
	return s.job(ctx, "/tasks/template-note", body)
}

func (s *Server) taskStatus(ctx context.Context, in taskIn) (any, error) {
	if err := needID("task_id", in.ID); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(time.Duration(min(max(in.Wait, 0), 50)) * time.Second)
	for {
		var d struct {
			Status *int   `json:"task_status"`
			Type   string `json:"task_type"`
			Reason any    `json:"task_status_reason"`
			Stages []struct {
				Code    string `json:"code"`
				State   string `json:"state"`
				Percent int    `json:"percent"`
			} `json:"task_stage"`
		}
		if err := s.c.get(ctx, v4+"/task-status/"+url.PathEscape(in.ID), nil, &d); err != nil {
			return nil, err
		}
		out := obj{"task_id": in.ID, "type": d.Type}
		switch {
		case d.Status == nil || *d.Status == 0:
			out["state"] = "running"
			for _, st := range d.Stages {
				if st.State != "done" {
					out["stage"] = st.Code
					break
				}
			}
			if time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(min(3*time.Second, time.Until(deadline)+time.Millisecond)):
				}
				continue
			}
		case *d.Status == taskDone:
			out["state"] = "done"
		default:
			out["state"], out["code"] = "failed", *d.Status
			if d.Reason != nil {
				out["reason"] = d.Reason
			}
		}
		return out, nil
	}
}

type templateIn struct {
	ID string `json:"template_id" jsonschema:"template id"`
}

type templateDetailIn struct {
	ID   string `json:"template_id" jsonschema:"template id"`
	Type string `json:"template_type" jsonschema:"official, community or custom"`
}

type queryIn struct {
	Query string `json:"query" jsonschema:"what to look for"`
}

type newTemplateIn struct {
	Name    string `json:"name" jsonschema:"template name"`
	Content string `json:"content" jsonschema:"the instructions for the AI, up to 32000 characters"`
}

type changeTemplateIn struct {
	ID      string `json:"template_id" jsonschema:"id of your own template"`
	Name    string `json:"name,omitempty" jsonschema:"new name; empty keeps the old one"`
	Content string `json:"content,omitempty" jsonschema:"new instructions; empty keeps the old ones"`
}

type ownTemplate struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Content string `json:"content"`
}

func (s *Server) ownTemplates(ctx context.Context) ([]ownTemplate, error) {
	var out []ownTemplate
	err := s.c.get(ctx, "/ai/customtemplates", url.Values{"language": {"en"}}, &out)
	return out, err
}

const maxTemplate = 32000

func checkTemplate(name, content string) error {
	if err := errors.Join(need("name", name), need("content", content)); err != nil {
		return err
	}
	if n := len([]rune(content)); n > maxTemplate {
		return fmt.Errorf("content has %d characters, the limit is %d", n, maxTemplate)
	}
	return nil
}

func (s *Server) registerTemplates(srv *mcp.Server) {
	tool(srv, "plaud_list_templates", "List your own summary templates with their text.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			list, err := s.ownTemplates(ctx)
			if err != nil {
				return nil, err
			}
			return obj{"template_type": "custom", "templates": list}, nil
		})
	tool(srv, "plaud_search_templates", "Search official and community summary templates.", readOnly,
		func(ctx context.Context, in queryIn) (any, error) {
			if err := need("query", in.Query); err != nil {
				return nil, err
			}
			var out json.RawMessage
			err := s.c.post(ctx, "/summary/community/search", obj{"query": in.Query, "language_os": "en"}, &out)
			return out, err
		})
	tool(srv, "plaud_get_template", "Show one official, community or own template.", readOnly,
		func(ctx context.Context, in templateDetailIn) (any, error) {
			if err := errors.Join(needID("template_id", in.ID), need("template_type", in.Type)); err != nil {
				return nil, err
			}
			var out json.RawMessage
			err := s.c.post(ctx, "/summary/community/templates/detail",
				obj{"template_id": in.ID, "template_type": in.Type, "language_os": "en"}, &out)
			return out, err
		})
	tool(srv, "plaud_create_template", "Create your own summary template.", adding,
		func(ctx context.Context, in newTemplateIn) (any, error) {
			if err := checkTemplate(in.Name, in.Content); err != nil {
				return nil, err
			}
			var out json.RawMessage
			err := s.c.post(ctx, "/ai/customtemplates", obj{"name": in.Name, "content": in.Content}, &out)
			return done(out, err)
		})
	tool(srv, "plaud_update_template", "Change the name or text of your own template.", changing,
		func(ctx context.Context, in changeTemplateIn) (any, error) {
			if err := needID("template_id", in.ID); err != nil {
				return nil, err
			}
			list, err := s.ownTemplates(ctx)
			if err != nil {
				return nil, err
			}
			for _, t := range list {
				if t.ID != in.ID {
					continue
				}
				name, content := or(in.Name, t.Name), or(in.Content, t.Content)
				if err := checkTemplate(name, content); err != nil {
					return nil, err
				}
				var out json.RawMessage
				err := s.c.call(ctx, "PATCH", "/ai/customtemplates/"+in.ID, obj{"name": name, "content": content}, &out)
				return done(out, err)
			}
			return nil, errors.New("you have no template with this id")
		})
	tool(srv, "plaud_delete_template", "Delete your own template for good. It cannot be restored.", changing,
		func(ctx context.Context, in templateIn) (any, error) {
			if err := needID("template_id", in.ID); err != nil {
				return nil, err
			}
			return done(nil, s.c.call(ctx, "DELETE", "/ai/customtemplates/"+in.ID, nil, nil))
		})
}

// done reports success even when Plaud's answer is empty.
func done(out json.RawMessage, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if len(out) == 0 || string(out) == "null" {
		return obj{"ok": true}, nil
	}
	return out, nil
}
