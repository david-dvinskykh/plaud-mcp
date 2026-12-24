package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server holds what the tools share.
type Server struct {
	c        *Client
	localDir string

	loginMu     sync.Mutex
	loginBase   string
	loginHandle string
}

type noArgs struct{}

func ptr[T any](v T) *T { return &v }

var (
	readOnly = &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: ptr(false), OpenWorldHint: ptr(true)}
	adding   = &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(true)}
	changing = &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)}
)

// tool registers a handler. A string result is sent as is, anything else as JSON.
func tool[In any](srv *mcp.Server, name, desc string, ann *mcp.ToolAnnotations, fn func(context.Context, In) (any, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: desc, Annotations: ann},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			out, err := fn(ctx, in)
			if err != nil {
				msg := err.Error()
				if isStatus(err, statusVersionConflict) {
					msg += ". It was changed elsewhere in the meantime, call the tool again."
				}
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
			}
			text, ok := out.(string)
			if !ok {
				b, err := marshal(out)
				if err != nil {
					return nil, nil, err
				}
				text = string(b)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
}

// marshal keeps <, > and & readable.
func marshal(v any) ([]byte, error) {
	var sb strings.Builder
	e := json.NewEncoder(&sb)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(sb.String(), "\n")), nil
}

func need(field, v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New(field + " must not be empty")
	}
	return nil
}

func isFile(id string) bool { return strings.HasPrefix(id, "f_") && safeID(id) }
func isNode(id string) bool { return strings.HasPrefix(id, "n_") && safeID(id) }

func needFile(id string) error {
	if !isFile(id) {
		return errors.New("recording_id must start with f_; plaud_list_recordings shows the ids")
	}
	return nil
}

// safeID accepts ids that can go into a path as they are.
func safeID(id string) bool {
	if id == "" || len(id) > 200 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func needID(field, id string) error {
	if !safeID(id) {
		return errors.New(field + " is missing or malformed")
	}
	return nil
}

func or[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

type obj = map[string]any
