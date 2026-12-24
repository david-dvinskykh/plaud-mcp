package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listFolderIn struct {
	ID     string `json:"folder_id,omitempty" jsonschema:"folder id, starts with n_; empty for the top level"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many items, 1-300, default 100"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
}

type pageIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"how many items, 1-300, default 50"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
}

type createFolderIn struct {
	Name   string `json:"name" jsonschema:"folder name"`
	Parent string `json:"parent_folder_id,omitempty" jsonschema:"where to create it; empty for the top level"`
}

type renameFolderIn struct {
	ID   string `json:"folder_id" jsonschema:"folder id, starts with n_"`
	Name string `json:"name" jsonschema:"new name"`
}

type itemsIn struct {
	IDs []string `json:"ids" jsonschema:"recording ids (f_...) and folder ids (n_...), 1-50"`
}

type moveIn struct {
	IDs    []string `json:"ids" jsonschema:"recording ids (f_...) and folder ids (n_...), 1-50"`
	Target string   `json:"target_folder_id,omitempty" jsonschema:"destination folder; empty for Plaud's default Recordings folder"`
}

type searchIn struct {
	Query    string `json:"query" jsonschema:"what to look for in names, transcripts and notes"`
	From     string `json:"from_date,omitempty" jsonschema:"YYYY-MM-DD, inclusive, UTC"`
	To       string `json:"to_date,omitempty" jsonschema:"YYYY-MM-DD, inclusive, UTC"`
	Speakers bool   `json:"speakers_only,omitempty" jsonschema:"match speaker names only"`
	Kind     string `json:"kind,omitempty" jsonschema:"Recordings, Document or Other; empty for all"`
}

func (s *Server) registerLibrary(srv *mcp.Server) {
	tool(srv, "plaud_list_folder", "List what a folder contains. Without an id, lists the top-level folders.", readOnly,
		func(ctx context.Context, in listFolderIn) (any, error) {
			id := or(in.ID, "root")
			if id != "root" && !isNode(id) {
				return nil, errors.New("folder_id must start with n_")
			}
			path := "/folders/content"
			if id == "root" {
				path = "/folders/children"
			}
			q := url.Values{"node_id": {id}}
			if in.Cursor != "" {
				q.Set("cursor", in.Cursor)
			}
			p, err := s.c.folderPage(ctx, path, q, clamp(in.Limit, 100, 300))
			if err != nil {
				return nil, err
			}
			return pageView(p), nil
		})
	tool(srv, "plaud_list_trash", "List recordings and folders in the trash, latest first.", readOnly,
		func(ctx context.Context, in pageIn) (any, error) {
			q := trashQuery()
			if in.Cursor != "" {
				q.Set("cursor", in.Cursor)
			}
			p, err := s.c.folderPage(ctx, "/folders/content", q, clamp(in.Limit, 50, 300))
			if err != nil {
				return nil, err
			}
			return pageView(p), nil
		})
	tool(srv, "plaud_create_folder", "Create a folder.", adding,
		func(ctx context.Context, in createFolderIn) (any, error) {
			if err := need("name", in.Name); err != nil {
				return nil, err
			}
			parent := or(in.Parent, "root")
			if parent != "root" && !isNode(parent) {
				return nil, errors.New("parent_folder_id must start with n_")
			}
			var out json.RawMessage
			err := s.c.post(ctx, v4+"/nodes/folder", obj{"parent_node_id": parent, "name": in.Name,
				"color": "folder-color-default", "icon": "e627"}, &out)
			if err != nil {
				return nil, err
			}
			var n struct {
				node
				Items []node `json:"items"`
			}
			if json.Unmarshal(out, &n) == nil {
				if len(n.Items) > 0 {
					n.node = n.Items[0]
				}
				if n.NodeID != "" {
					return obj{"folder_id": n.NodeID, "name": in.Name}, nil
				}
			}
			return out, nil
		})
	tool(srv, "plaud_rename_folder", "Rename a folder.", changing,
		func(ctx context.Context, in renameFolderIn) (any, error) {
			if err := need("name", in.Name); err != nil {
				return nil, err
			}
			n, err := s.c.folder(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			if n.SystemType != 0 {
				return nil, fmt.Errorf("%q is a system folder and cannot be changed", n.Name)
			}
			if err := s.c.call(ctx, http.MethodPatch, v4+"/nodes/rename/"+in.ID, obj{"name": in.Name, "origin_version": n.Version}, nil); err != nil {
				return nil, err
			}
			return obj{"folder_id": in.ID, "name": in.Name}, nil
		})
	tool(srv, "plaud_move", "Move recordings and folders into another folder. A recording takes its notes along.", changing, s.move)
	tool(srv, "plaud_trash", "Move recordings and folders to the trash. plaud_restore brings them back. This server cannot delete anything from the trash.", changing,
		func(ctx context.Context, in itemsIn) (any, error) {
			refs, err := s.units(ctx, in.IDs)
			if err != nil {
				return nil, err
			}
			items, err := s.c.changeNodes(ctx, http.MethodDelete, "trash", obj{"items": refs, "enable_move_parent_to_trash": false})
			if err != nil {
				return nil, err
			}
			return obj{"trashed": items}, nil
		})
	tool(srv, "plaud_restore", "Bring recordings and folders back from the trash. Use the ids from plaud_list_trash.", adding, s.restore)
	tool(srv, "plaud_search", "Search recordings, transcripts, notes and documents.", readOnly, s.search)
	tool(srv, "plaud_list_unread", "List recordings whose AI results have not been opened yet.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			var out json.RawMessage
			err := s.c.get(ctx, v4+"/unread/files", url.Values{"ppc_status": {"1"}}, &out)
			return out, err
		})
}

func trashQuery() url.Values {
	return url.Values{"scope": {"trash"}, "sort_by": {"trashed_at"}, "sort_order": {"desc"}}
}

const maxBatch = 50

func checkBatch(ids []string) error {
	if len(ids) == 0 || len(ids) > maxBatch {
		return fmt.Errorf("give 1-%d ids", maxBatch)
	}
	for _, id := range ids {
		if !isFile(id) && !isNode(id) {
			return fmt.Errorf("%q is not a recording (f_...) or folder (n_...) id", id)
		}
	}
	return nil
}

func (s *Server) units(ctx context.Context, ids []string) ([]nodeRef, error) {
	if err := checkBatch(ids); err != nil {
		return nil, err
	}
	var out []nodeRef
	seen := map[string]bool{}
	for _, id := range ids {
		r, err := s.c.unit(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		if !seen[r.NodeID] {
			seen[r.NodeID] = true
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *Server) move(ctx context.Context, in moveIn) (any, error) {
	target := in.Target
	if target == "" {
		id, err := s.c.systemFolder(ctx, folderRecordings)
		if err != nil {
			return nil, err
		}
		target = id
	} else if !isNode(target) {
		return nil, errors.New("target_folder_id must start with n_")
	}
	refs, err := s.units(ctx, in.IDs)
	if err != nil {
		return nil, err
	}
	items, err := s.c.changeNodes(ctx, http.MethodPost, "move", obj{"target_node_id": target, "items": refs, "enable_move_parent_to_trash": false})
	if err != nil {
		return nil, err
	}
	return obj{"moved": items}, nil
}

func (s *Server) restore(ctx context.Context, in itemsIn) (any, error) {
	if err := checkBatch(in.IDs); err != nil {
		return nil, err
	}
	p, err := s.c.folderPage(ctx, "/folders/content", trashQuery(), allNodes)
	if err != nil {
		return nil, err
	}
	var refs []nodeRef
	for _, id := range in.IDs {
		found := false
		for _, n := range p.Items {
			if n.NodeID == id || n.FileID == id {
				refs = append(refs, nodeRef{n.NodeID, n.Version})
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%s is not in the trash; a recording may be there inside its folder, see plaud_list_trash", id)
		}
	}
	items, err := s.c.changeNodes(ctx, http.MethodPost, "restore", obj{"items": refs})
	if err != nil {
		return nil, err
	}
	return obj{"restored": items}, nil
}

func (s *Server) search(ctx context.Context, in searchIn) (any, error) {
	if err := need("query", in.Query); err != nil {
		return nil, err
	}
	body := obj{
		"appid": "10002", "query": in.Query, "sort": obj{"field": "relevance"}, "data": obj{"app_language": "en_US"},
		"search_trace_id": randomHex(16), "search_session_id": dashed(uuidv7(time.Now())),
	}
	if in.Kind != "" {
		body["file_types"] = []string{in.Kind}
	}
	if in.Speakers {
		body["speaker_only"] = true
	}
	for _, d := range []struct {
		key, val string
		add      time.Duration
	}{{"date_from", in.From, 0}, {"date_to", in.To, 24*time.Hour - time.Millisecond}} {
		if d.val == "" {
			continue
		}
		t, err := time.Parse(time.DateOnly, d.val)
		if err != nil {
			return nil, fmt.Errorf("%s must look like 2026-01-31", d.key)
		}
		body[d.key] = t.Add(d.add).UnixMilli()
	}
	var r struct {
		Total int `json:"total"`
		List  []struct {
			NodeID  string          `json:"node_id"`
			FileID  string          `json:"file_id"`
			Name    string          `json:"name"`
			Path    json.RawMessage `json:"path"`
			Created int64           `json:"created_at_ms"`
			Object  struct {
				Type    string `json:"object_type"`
				Content string `json:"content"`
			} `json:"object"`
		} `json:"list"`
	}
	if err := s.c.post(ctx, "/search-app/v4/search", body, &r); err != nil {
		return nil, err
	}
	hits := []obj{}
	for _, h := range r.List {
		v := obj{"name": h.Name}
		if h.FileID != "" {
			v["recording_id"] = h.FileID
		} else {
			v["folder_id"] = h.NodeID
		}
		if h.Created > 0 {
			v["created"] = stamp(h.Created)
		}
		if len(h.Path) > 0 && string(h.Path) != "null" {
			v["path"] = h.Path
		}
		if h.Object.Content != "" {
			v["found_in"], v["text"] = h.Object.Type, stripRefs(h.Object.Content)
		}
		hits = append(hits, v)
	}
	return obj{"total": r.Total, "results": hits}, nil
}
