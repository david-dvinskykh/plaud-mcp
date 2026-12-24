package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	typeFolder = 1

	folderRecordings = 1 // system folder where recordings live by default

	audioObject      = "AUDIO"
	transcriptObject = "TRANSCRIPT"
	polishedObject   = "POLISHED_TRANSCRIPT"
	summaryObject    = "SUMMARY"
	outlineObject    = "OUTLINE"

	taskDone = 1
)

// node is a folder or a recording in Plaud's file tree.
type node struct {
	NodeID     string `json:"node_id"`
	ParentID   string `json:"parent_id"`
	FileID     string `json:"file_id"`
	Type       int    `json:"type"`
	FileType   string `json:"file_type"`
	Name       string `json:"name"`
	SystemType int    `json:"system_folder_type"`
	Version    int64  `json:"version_ms"`
	Created    int64  `json:"created_at_show_ms"`
	Updated    int64  `json:"updated_at_show_ms"`
	Trashed    int64  `json:"trashed_at_ms"`
	Duration   int64  `json:"duration_ms"`
	Children   int    `json:"child_count"`
	Folder     struct {
		Name string `json:"name"`
	} `json:"parent_folder"`
}

func (n node) view() obj {
	v := obj{"name": n.Name}
	if n.FileID != "" {
		v["recording_id"] = n.FileID
		if n.Duration > 0 {
			v["duration"] = clock(n.Duration)
		}
		if n.FileType != "" && n.FileType != "REC" {
			v["file_type"] = n.FileType
		}
	} else {
		v["folder_id"] = n.NodeID
		v["items"] = n.Children
	}
	if n.Folder.Name != "" {
		v["folder"] = n.Folder.Name
	}
	for k, ms := range map[string]int64{"created": n.Created, "updated": n.Updated, "trashed": n.Trashed} {
		if ms > 0 {
			v[k] = stamp(ms)
		}
	}
	return v
}

func views(ns []node) []obj {
	out := make([]obj, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.view())
	}
	return out
}

type page struct {
	Items []node `json:"items"`
	Next  string `json:"next_cursor"`
}

type folderRef struct {
	ID   string `json:"folder_id"`
	Name string `json:"name"`
}

type object struct {
	ID        string          `json:"object_id"`
	Type      string          `json:"object_type"`
	Language  string          `json:"language"`
	ContentID string          `json:"content_id"`
	URL       string          `json:"content_url"`
	Version   int64           `json:"version_ms"`
	Status    *int            `json:"task_status"`
	Extra     json.RawMessage `json:"extra"`
}

type detail struct {
	Node struct {
		NodeID   string    `json:"node_id"`
		ParentID string    `json:"parent_id"`
		Name     string    `json:"name"`
		Version  int64     `json:"version_ms"`
		Folder   folderRef `json:"folder"`
		Display  folderRef `json:"display_folder"`
	} `json:"node"`
	Meta struct {
		FileID    string `json:"file_id"`
		FileType  string `json:"file_type"`
		Duration  int64  `json:"duration"`
		StartTime int64  `json:"start_time"`
	} `json:"meta"`
	Objects []object `json:"objects"`
	Task    struct {
		Running []json.RawMessage `json:"in_progress_tasks"`
	} `json:"task"`
}

func (d *detail) object(typ string) *object {
	for i := range d.Objects {
		if d.Objects[i].Type == typ {
			return &d.Objects[i]
		}
	}
	return nil
}

func (d *detail) ready(typ string) bool {
	o := d.object(typ)
	return o != nil && o.URL != "" && (o.Status == nil || *o.Status == taskDone)
}

// wrapper is the folder Plaud keeps a recording and its notes in, or "" when
// the recording lies in an ordinary folder.
func (d *detail) wrapper() string {
	if d.Node.Folder.ID != "" && d.Node.Folder.ID != d.Node.Display.ID && d.Node.Folder.ID == d.Node.ParentID {
		return d.Node.Folder.ID
	}
	return ""
}

func (d *detail) started() time.Time {
	if d.Meta.StartTime > 0 {
		return time.UnixMilli(d.Meta.StartTime)
	}
	return time.Now()
}

func (c *Client) detail(ctx context.Context, fileID string) (*detail, error) {
	if err := needFile(fileID); err != nil {
		return nil, err
	}
	var d detail
	if err := c.get(ctx, v4+"/files/detail/"+fileID, nil, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// content downloads a transcript, summary or outline from storage.
func (c *Client) content(ctx context.Context, o *object) ([]byte, error) {
	u, err := url.Parse(o.URL)
	if err != nil || o.URL == "" {
		return nil, errors.New("this content is not ready yet")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("Plaud returned a bad content link")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage answered HTTP %d", resp.StatusCode)
	}
	b, err := readLimited(resp.Body, maxResponse)
	if err != nil {
		return nil, err
	}
	if len(b) > 2 && b[0] == 0x1f && b[1] == 0x8b {
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		return readLimited(z, maxResponse)
	}
	return b, nil
}

// segment keeps every field Plaud sent, because an edit writes the whole
// transcript back.
type segment map[string]any

func (s segment) str(k string) string { v, _ := s[k].(string); return v }
func (s segment) ms(k string) int64 {
	n, _ := s[k].(json.Number)
	if i, err := n.Int64(); err == nil {
		return i
	}
	f, _ := n.Float64()
	return int64(f)
}

func parseSegments(b []byte) ([]segment, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out []segment
	if err := dec.Decode(&out); err != nil {
		return nil, errors.New("the transcript has an unknown format")
	}
	return out, nil
}

func (c *Client) segments(ctx context.Context, o *object) ([]segment, error) {
	b, err := c.content(ctx, o)
	if err != nil {
		return nil, err
	}
	return parseSegments(b)
}

func (c *Client) saveContent(ctx context.Context, fileID string, o *object, content string) error {
	return c.call(ctx, http.MethodPatch, v4+"/files/update/content/"+fileID, obj{
		"object_id": o.ID, "content_id": o.ContentID, "content": content, "origin_version": o.Version,
	}, nil)
}

var refLink = regexp.MustCompile(`\[([^\]\n]*)\]\(plaud://[^)]*\)`)

// stripRefs removes the app's internal citation links from generated text.
func stripRefs(s string) string { return refLink.ReplaceAllString(s, "$1") }

// children lists the folders and files directly inside a folder.
func (c *Client) folderPage(ctx context.Context, path string, q url.Values, limit int) (page, error) {
	var out page
	for {
		q.Set("page_size", strconv.Itoa(min(limit-len(out.Items), 100)))
		var p page
		if err := c.get(ctx, v4+path, q, &p); err != nil {
			return out, err
		}
		out.Items = append(out.Items, p.Items...)
		out.Next = p.Next
		if p.Next == "" || len(p.Items) == 0 || len(out.Items) >= limit {
			return out, nil
		}
		q.Set("cursor", p.Next)
	}
}

const allNodes = 5000

func (c *Client) systemFolder(ctx context.Context, typ int) (string, error) {
	p, err := c.folderPage(ctx, "/folders/children", url.Values{"node_id": {"root"}}, allNodes)
	if err != nil {
		return "", err
	}
	for _, n := range p.Items {
		if n.SystemType == typ {
			return n.NodeID, nil
		}
	}
	return "", errors.New("Plaud did not list its system folders")
}

// folder looks up a folder's node, which carries the version every change needs.
func (c *Client) folder(ctx context.Context, id string) (*node, error) {
	if !isNode(id) {
		return nil, errors.New("folder_id must start with n_; plaud_list_folder shows the ids")
	}
	var crumbs struct {
		Items []node `json:"items"`
	}
	if err := c.get(ctx, v4+"/nodes/"+id+"/breadcrumb", nil, &crumbs); err != nil {
		return nil, err
	}
	parent := "root"
	for _, n := range crumbs.Items {
		if n.NodeID == id {
			break
		}
		parent = n.NodeID
	}
	p, err := c.folderPage(ctx, "/folders/children", url.Values{"node_id": {parent}}, allNodes)
	if err != nil {
		return nil, err
	}
	for i := range p.Items {
		if p.Items[i].NodeID == id {
			return &p.Items[i], nil
		}
	}
	return nil, fmt.Errorf("folder %s was not found", id)
}

type nodeRef struct {
	NodeID  string `json:"node_id"`
	Version int64  `json:"origin_version"`
}

// unit resolves an id to the node that moves as a whole. A recording travels
// with its own folder, so its notes stay with it, unless that folder also
// holds other recordings.
func (c *Client) unit(ctx context.Context, id string) (nodeRef, error) {
	if isNode(id) {
		n, err := c.folder(ctx, id)
		if err != nil {
			return nodeRef{}, err
		}
		if n.SystemType != 0 {
			return nodeRef{}, fmt.Errorf("%q is a system folder and cannot be changed", n.Name)
		}
		return nodeRef{id, n.Version}, nil
	}
	d, err := c.detail(ctx, id)
	if err != nil {
		return nodeRef{}, err
	}
	self := nodeRef{d.Node.NodeID, d.Node.Version}
	w := d.wrapper()
	if w == "" {
		return self, nil
	}
	p, err := c.folderPage(ctx, "/folders/content", url.Values{"node_id": {w}}, allNodes)
	if err != nil {
		return nodeRef{}, err
	}
	for _, n := range p.Items {
		if n.NodeID != d.Node.NodeID && (n.Type == typeFolder || n.FileType == "REC") {
			return self, nil
		}
	}
	f, err := c.folder(ctx, w)
	if err != nil {
		return nodeRef{}, err
	}
	if f.SystemType != 0 {
		return self, nil
	}
	return nodeRef{w, f.Version}, nil
}

// changeNodes runs a batch change. Plaud reports items it refused inside a
// successful answer.
func (c *Client) changeNodes(ctx context.Context, method, action string, body obj) ([]obj, error) {
	var d struct {
		Items  []node `json:"items"`
		Failed []struct {
			NodeID  string `json:"node_id"`
			Name    string `json:"name"`
			Message string `json:"error_message"`
			Code    any    `json:"error_code"`
		} `json:"failed"`
	}
	if err := c.call(ctx, method, v4+"/nodes/"+action, body, &d); err != nil {
		return nil, err
	}
	if len(d.Failed) > 0 {
		var why []string
		for _, f := range d.Failed {
			why = append(why, fmt.Sprintf("%s: %s", or(f.Name, f.NodeID), or(f.Message, fmt.Sprint(f.Code))))
		}
		return nil, fmt.Errorf("Plaud refused %d of %d items: %s", len(d.Failed), len(d.Failed)+len(d.Items), strings.Join(why, "; "))
	}
	return views(d.Items), nil
}

func stamp(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }

func clock(ms int64) string {
	s := ms / 1000
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s/60%60, s%60)
}
