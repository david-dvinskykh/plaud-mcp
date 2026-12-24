package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type recordingIn struct {
	ID string `json:"recording_id" jsonschema:"recording id, starts with f_"`
}

type listRecordingsIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"how many to return, 1-300, default 20"`
	SortBy string `json:"sort_by,omitempty" jsonschema:"created_at (default), updated_at or name"`
	Order  string `json:"order,omitempty" jsonschema:"desc (default) or asc"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
}

type transcriptIn struct {
	ID       string  `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Format   string  `json:"format,omitempty" jsonschema:"txt (default), md, srt or json; json shows the line numbers that plaud_edit_transcript needs"`
	Original bool    `json:"original,omitempty" jsonschema:"true for the raw transcript instead of the polished one"`
	From     float64 `json:"from_seconds,omitempty" jsonschema:"only lines that end after this moment"`
	To       float64 `json:"to_seconds,omitempty" jsonschema:"only lines that start before this moment"`
}

type exportIn struct {
	ID         string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	What       string `json:"what" jsonschema:"summary or transcript"`
	Format     string `json:"format" jsonschema:"docx or pdf; for txt, md and srt use plaud_get_transcript"`
	NoTimes    bool   `json:"without_timestamps,omitempty" jsonschema:"transcript only"`
	NoSpeakers bool   `json:"without_speakers,omitempty" jsonschema:"transcript only"`
}

type renameIn struct {
	ID   string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Name string `json:"name" jsonschema:"new name"`
}

type lineEdit struct {
	Line    *int    `json:"line" jsonschema:"line number from plaud_get_transcript with format json, starting at 0"`
	Text    *string `json:"text,omitempty" jsonschema:"new text of the line"`
	Speaker *string `json:"speaker,omitempty" jsonschema:"new speaker of this line only"`
}

type editTranscriptIn struct {
	ID       string     `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Original bool       `json:"original,omitempty" jsonschema:"true to edit the raw transcript instead of the polished one"`
	Edits    []lineEdit `json:"edits,omitempty" jsonschema:"changes by line number"`
	Find     string     `json:"find,omitempty" jsonschema:"literal text to replace in every line, case sensitive"`
	Replace  string     `json:"replace,omitempty" jsonschema:"replacement for find"`
}

type speakerIn struct {
	ID   string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	From string `json:"from" jsonschema:"speaker label as shown in the transcript, e.g. Speaker 1"`
	To   string `json:"to" jsonschema:"new speaker name"`
}

type editSummaryIn struct {
	ID       string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Markdown string `json:"markdown" jsonschema:"the whole new summary in Markdown; it replaces the old text"`
}

type span struct {
	Start float64 `json:"start_seconds" jsonschema:"start of the part to keep"`
	End   float64 `json:"end_seconds" jsonschema:"end of the part to keep"`
}

type trimIn struct {
	ID   string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	Keep []span `json:"keep" jsonschema:"parts to keep, in order, 1-100"`
}

type mergeIn struct {
	IDs  []string `json:"recording_ids" jsonschema:"at least two recordings from the same folder, in order"`
	Name string   `json:"name" jsonschema:"name of the merged recording"`
}

func (s *Server) registerRecordings(srv *mcp.Server) {
	tool(srv, "plaud_list_recordings", "List recordings, newest first.", readOnly, s.listRecordings)
	tool(srv, "plaud_get_recording", "Show one recording: name, folder, length, what is ready (transcript, summary, outline), jobs still running and files kept next to it, such as extra notes.", readOnly, s.getRecording)
	tool(srv, "plaud_get_transcript", "Read the transcript with speakers and times.", readOnly, s.getTranscript)
	tool(srv, "plaud_get_notes", "Read the AI summary (Markdown) and outline of a recording. Also reads an extra note by its own f_ id.", readOnly, s.getNotes)
	tool(srv, "plaud_get_audio_url", "Get a temporary download link to the audio. Anyone with the link can download it until it expires.", readOnly,
		func(ctx context.Context, in recordingIn) (any, error) {
			d, err := s.c.detail(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			o := d.object(audioObject)
			if o == nil || o.URL == "" {
				return nil, errors.New("this recording has no audio")
			}
			return obj{"name": d.Node.Name, "url": o.URL}, nil
		})
	tool(srv, "plaud_export", "Export the summary or transcript to Word or PDF and get a temporary download link.", readOnly, s.export)
	tool(srv, "plaud_upload", "Upload audio (any common format) or a document (pdf, txt, md) to Plaud. Plaud's AutoFlow rules may start transcription by themselves; otherwise call plaud_transcribe.", adding, s.upload)
	tool(srv, "plaud_attach_file", "Attach a document, image or text file to an existing recording.", adding, s.attach)
	tool(srv, "plaud_rename_recording", "Rename a recording.", changing, s.renameRecording)
	tool(srv, "plaud_edit_transcript", "Correct the transcript: change lines by number, or find and replace text in all lines.", changing, s.editTranscript)
	tool(srv, "plaud_rename_speaker", "Rename a speaker in the whole transcript and add the name to Plaud's speaker list.", changing, s.renameSpeaker)
	tool(srv, "plaud_edit_summary", "Replace the text of the summary.", changing, s.editSummary)
	tool(srv, "plaud_trim_audio", "Cut a recording down to the parts to keep. The result is a new recording, the original stays.", adding, s.trim)
	tool(srv, "plaud_merge_recordings", "Join recordings from one folder into a new recording. The originals stay.", adding, s.merge)
}

func (s *Server) listRecordings(ctx context.Context, in listRecordingsIn) (any, error) {
	q := url.Values{"sort_by": {or(in.SortBy, "created_at")}, "sort_order": {or(in.Order, "desc")}}
	if in.Cursor != "" {
		q.Set("cursor", in.Cursor)
	}
	p, err := s.c.folderPage(ctx, "/recordings/all", q, clamp(in.Limit, 20, 300))
	if err != nil {
		return nil, err
	}
	return pageView(p), nil
}

func pageView(p page) obj {
	out := obj{"items": views(p.Items)}
	if p.Next != "" {
		out["next_cursor"] = p.Next
	}
	return out
}

func clamp(v, def, hi int) int {
	if v <= 0 {
		return def
	}
	return min(v, hi)
}

func (s *Server) getRecording(ctx context.Context, in recordingIn) (any, error) {
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	out := obj{
		"recording_id": in.ID,
		"name":         d.Node.Name,
		"duration":     clock(d.Meta.Duration),
		"folder":       obj{"folder_id": d.Node.Display.ID, "name": d.Node.Display.Name},
		"transcript":   d.ready(transcriptObject) || d.ready(polishedObject),
		"summary":      d.ready(summaryObject),
		"outline":      d.ready(outlineObject),
		"processing":   len(d.Task.Running) > 0,
	}
	if d.Meta.StartTime > 0 {
		out["recorded"] = stamp(d.Meta.StartTime)
	}
	if o := d.object(transcriptObject); o != nil && o.Language != "" {
		out["language"] = o.Language
	}
	if w := d.wrapper(); w != "" {
		p, err := s.c.folderPage(ctx, "/folders/content", url.Values{"node_id": {w}}, 300)
		if err != nil {
			return nil, err
		}
		var near []node
		for _, n := range p.Items {
			if n.NodeID != d.Node.NodeID {
				near = append(near, n)
			}
		}
		if len(near) > 0 {
			out["related"] = views(near)
		}
	}
	return out, nil
}

// transcriptOf picks the polished transcript unless original is asked for.
func transcriptOf(d *detail, original bool) (*object, error) {
	if !original && d.ready(polishedObject) {
		return d.object(polishedObject), nil
	}
	if d.ready(transcriptObject) {
		return d.object(transcriptObject), nil
	}
	if len(d.Task.Running) > 0 {
		return nil, errors.New("Plaud is still working on this recording, try again in a minute")
	}
	return nil, errors.New("this recording has no transcript yet; start it with plaud_transcribe")
}

func (s *Server) getTranscript(ctx context.Context, in transcriptIn) (any, error) {
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	o, err := transcriptOf(d, in.Original)
	if err != nil {
		return nil, err
	}
	segs, err := s.c.segments(ctx, o)
	if err != nil {
		return nil, err
	}
	keep := func(sg segment) bool {
		return float64(sg.ms("end_time")) >= in.From*1000 && (in.To <= 0 || float64(sg.ms("start_time")) <= in.To*1000)
	}
	if in.Format == "json" {
		lines := []obj{}
		for i, sg := range segs {
			if keep(sg) {
				lines = append(lines, obj{"line": i, "start": clock(sg.ms("start_time")), "end": clock(sg.ms("end_time")),
					"speaker": speaker(sg), "text": sg.str("content")})
			}
		}
		return obj{"name": d.Node.Name, "lines": lines}, nil
	}
	var picked []segment
	for _, sg := range segs {
		if keep(sg) {
			picked = append(picked, sg)
		}
	}
	return renderTranscript(picked, or(in.Format, "txt"), d.Node.Name)
}

func (s *Server) getNotes(ctx context.Context, in recordingIn) (any, error) {
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	out := obj{"name": d.Node.Name}
	for i := range d.Objects {
		o := &d.Objects[i]
		switch o.Type {
		case audioObject, transcriptObject, polishedObject:
			continue
		}
		if !d.ready(o.Type) {
			continue
		}
		b, err := s.c.content(ctx, o)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(o.Type)
		if o.Type != outlineObject {
			if json.Valid(b) || strings.Contains(string(b), "\x00") {
				continue // not text: an attached file
			}
			out[key] = stripRefs(string(b))
			continue
		}
		segs, err := parseSegments(b)
		if err != nil {
			return nil, err
		}
		topics := []obj{}
		for _, sg := range segs {
			topics = append(topics, obj{"start": clock(sg.ms("start_time")), "end": clock(sg.ms("end_time")), "topic": sg.str("topic")})
		}
		out[key] = topics
	}
	if len(out) == 1 {
		if len(d.Task.Running) > 0 {
			return nil, errors.New("Plaud is still working on this recording, try again in a minute")
		}
		return nil, errors.New("this recording has no summary yet; start it with plaud_transcribe or plaud_summarize")
	}
	return out, nil
}

func (s *Server) export(ctx context.Context, in exportIn) (any, error) {
	format := strings.ToUpper(in.Format)
	if format != "DOCX" && format != "PDF" {
		return nil, errors.New("format must be docx or pdf")
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	body := obj{"file_id": in.ID, "to_format": format, "title": d.Node.Name,
		"create_time": d.started().UTC().Format(time.DateTime)}
	switch in.What {
	case "summary":
		if !d.ready(summaryObject) {
			return nil, errors.New("this recording has no summary yet")
		}
		b, err := s.c.content(ctx, d.object(summaryObject))
		if err != nil {
			return nil, err
		}
		body["prompt_type"], body["content"] = "summary", stripRefs(string(b))
	case "transcript":
		o, err := transcriptOf(d, false)
		if err != nil {
			return nil, err
		}
		segs, err := s.c.segments(ctx, o)
		if err != nil {
			return nil, err
		}
		body["prompt_type"], body["content"] = "trans", segs
		body["with_timestamp"], body["with_speaker"] = flag(!in.NoTimes), flag(!in.NoSpeakers)
	default:
		return nil, errors.New("what must be summary or transcript")
	}
	var out struct {
		URL string `json:"download_url"`
	}
	if err := s.c.post(ctx, v4+"/files/export", body, &out); err != nil {
		return nil, err
	}
	if out.URL == "" {
		return nil, errors.New("Plaud returned no download link")
	}
	return obj{"name": d.Node.Name + "." + strings.ToLower(format), "url": out.URL}, nil
}

func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Server) renameRecording(ctx context.Context, in renameIn) (any, error) {
	if err := need("name", in.Name); err != nil {
		return nil, err
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := s.c.call(ctx, http.MethodPatch, v4+"/nodes/rename/"+url.PathEscape(d.Node.NodeID),
		obj{"name": in.Name, "origin_version": d.Node.Version}, nil); err != nil {
		return nil, err
	}
	return obj{"recording_id": in.ID, "name": in.Name}, nil
}

func (s *Server) editTranscript(ctx context.Context, in editTranscriptIn) (any, error) {
	if len(in.Edits) == 0 && in.Find == "" {
		return nil, errors.New("give edits or find")
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	o, err := transcriptOf(d, in.Original)
	if err != nil {
		return nil, err
	}
	segs, err := s.c.segments(ctx, o)
	if err != nil {
		return nil, err
	}
	changed := map[int]bool{}
	for _, e := range in.Edits {
		if e.Line == nil || *e.Line < 0 || *e.Line >= len(segs) {
			return nil, fmt.Errorf("every edit needs a line between 0 and %d", len(segs)-1)
		}
		if e.Text != nil {
			segs[*e.Line]["content"] = *e.Text
			changed[*e.Line] = true
		}
		if e.Speaker != nil {
			segs[*e.Line]["speaker"] = *e.Speaker
			changed[*e.Line] = true
		}
	}
	if in.Find != "" {
		for i, sg := range segs {
			if old := sg.str("content"); strings.Contains(old, in.Find) {
				sg["content"] = strings.ReplaceAll(old, in.Find, in.Replace)
				changed[i] = true
			}
		}
	}
	if len(changed) == 0 {
		return nil, errors.New("nothing to change: the text was not found")
	}
	if err := s.saveSegments(ctx, in.ID, o, segs); err != nil {
		return nil, err
	}
	return obj{"recording_id": in.ID, "lines_changed": len(changed)}, nil
}

func (s *Server) saveSegments(ctx context.Context, fileID string, o *object, segs []segment) error {
	b, err := marshal(segs)
	if err != nil {
		return err
	}
	return s.c.saveContent(ctx, fileID, o, string(b))
}

func (s *Server) renameSpeaker(ctx context.Context, in speakerIn) (any, error) {
	if err := errors.Join(need("from", in.From), need("to", in.To)); err != nil {
		return nil, err
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if _, err := transcriptOf(d, false); err != nil {
		return nil, err
	}
	total := 0
	for _, typ := range []string{transcriptObject, polishedObject} {
		if !d.ready(typ) {
			continue
		}
		o := d.object(typ)
		segs, err := s.c.segments(ctx, o)
		if err != nil {
			return nil, err
		}
		n := 0
		for _, sg := range segs {
			if speaker(sg) == in.From {
				sg["speaker"] = in.To
				n++
			}
		}
		if n == 0 {
			continue
		}
		if err := s.saveSegments(ctx, in.ID, o, segs); err != nil {
			if total > 0 {
				return nil, fmt.Errorf("renamed in the raw transcript but not in the polished one: %w", err)
			}
			return nil, err
		}
		total = max(total, n)
	}
	if total == 0 {
		return nil, fmt.Errorf("no lines by %q in the transcript", in.From)
	}
	out := obj{"recording_id": in.ID, "lines_changed": total}
	if err := s.c.post(ctx, v4+"/speaker/names", obj{"names": []obj{{"name": in.To, "labeled_at": time.Now().UnixMilli()}}}, nil); err != nil {
		out["warning"] = "the name was not added to Plaud's speaker list: " + err.Error()
	}
	return out, nil
}

func (s *Server) editSummary(ctx context.Context, in editSummaryIn) (any, error) {
	if err := need("markdown", in.Markdown); err != nil {
		return nil, err
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if !d.ready(summaryObject) {
		return nil, errors.New("this recording has no summary yet")
	}
	if err := s.c.saveContent(ctx, in.ID, d.object(summaryObject), in.Markdown); err != nil {
		return nil, err
	}
	return obj{"recording_id": in.ID, "saved": true}, nil
}

func (s *Server) trim(ctx context.Context, in trimIn) (any, error) {
	if len(in.Keep) == 0 || len(in.Keep) > 100 {
		return nil, errors.New("give 1-100 parts to keep")
	}
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	var parts []obj
	for _, k := range in.Keep {
		start, end := int64(k.Start*1000), int64(k.End*1000)
		if start < 0 || end <= start || (d.Meta.Duration > 0 && end > d.Meta.Duration+999) {
			return nil, fmt.Errorf("part %g-%g s is outside the recording (%s) or empty", k.Start, k.End, clock(d.Meta.Duration))
		}
		if d.Meta.Duration > 0 {
			end = min(end, d.Meta.Duration)
		}
		parts = append(parts, obj{"start_ms": start, "end_ms": end})
	}
	return s.job(ctx, "/audio/trim", obj{"file_id": in.ID, "segments": parts, "auto_generate": false})
}

func (s *Server) merge(ctx context.Context, in mergeIn) (any, error) {
	if len(in.IDs) < 2 {
		return nil, errors.New("give at least two recordings")
	}
	if err := need("name", in.Name); err != nil {
		return nil, err
	}
	var target string
	for i, id := range in.IDs {
		d, err := s.c.detail(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		folder := or(d.Node.Display.ID, d.Node.ParentID)
		if i == 0 {
			target = folder
		} else if folder != target {
			return nil, errors.New("Plaud merges only recordings from the same folder; move them together first")
		}
	}
	return s.job(ctx, "/tasks/audio-merge", obj{"source_file_ids": in.IDs, "target_node_id": target, "file_name": in.Name,
		"preserve_original_summaries": true, "regen_after_merge": false})
}

// job starts background work and reports the ids to follow it with.
func (s *Server) job(ctx context.Context, path string, body obj) (any, error) {
	body["ppc_status"] = 1
	body["post_id"] = time.Now().UnixMilli()
	var d struct {
		Task   string `json:"task_id"`
		File   string `json:"file_id"`
		Target string `json:"target_file_id"`
		Note   string `json:"note_file_id"`
	}
	if err := s.c.post(ctx, v4+path, body, &d); err != nil {
		return nil, err
	}
	if d.Task == "" {
		return nil, errors.New("Plaud accepted the request but returned no task id; check the recording before trying again")
	}
	out := obj{"task_id": d.Task}
	if id := or(d.Target, d.File); id != "" {
		out["recording_id"] = id
	}
	if d.Note != "" {
		out["note_id"] = d.Note
	}
	return out, nil
}
