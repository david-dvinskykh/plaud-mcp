package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const sigma = "/sigma-agent/api/v1"

type askIn struct {
	Question string   `json:"question" jsonschema:"what to ask Plaud's assistant"`
	Files    []string `json:"recording_ids,omitempty" jsonschema:"recordings to answer from; empty lets the assistant search all"`
	Chat     string   `json:"chat_id,omitempty" jsonschema:"continue this chat; empty starts a new one"`
}

type chatIn struct {
	ID string `json:"chat_id" jsonschema:"chat id from plaud_list_chats"`
}

type limitIn struct {
	Limit int `json:"limit,omitempty" jsonschema:"how many, 1-100, default 20"`
}

func (s *Server) registerAsk(srv *mcp.Server) {
	tool(srv, "plaud_ask", "Ask Plaud's AI assistant about recordings and get its answer. Uses the plan's AI credits. Can take a minute or two.", adding, s.ask)
	tool(srv, "plaud_list_chats", "List earlier chats with Plaud's assistant.", readOnly,
		func(ctx context.Context, in limitIn) (any, error) {
			var out json.RawMessage
			err := s.c.get(ctx, sigma+"/sessions/grouped", url.Values{"limit": {strconv.Itoa(clamp(in.Limit, 20, 100))}}, &out)
			return out, err
		})
	tool(srv, "plaud_get_chat", "Read the messages of one chat with Plaud's assistant.", readOnly,
		func(ctx context.Context, in chatIn) (any, error) {
			if err := needID("chat_id", in.ID); err != nil {
				return nil, err
			}
			var d struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := s.c.get(ctx, sigma+"/sessions/"+in.ID+"/history", nil, &d); err != nil {
				return nil, err
			}
			msgs := []obj{}
			for _, m := range d.Messages {
				if t, ok := m.Content.(string); ok {
					m.Content = stripRefs(t)
				}
				msgs = append(msgs, obj{"role": m.Role, "content": m.Content})
			}
			return obj{"chat_id": in.ID, "messages": msgs}, nil
		})
	tool(srv, "plaud_delete_chat", "Delete a chat with Plaud's assistant for good.", changing,
		func(ctx context.Context, in chatIn) (any, error) {
			if err := needID("chat_id", in.ID); err != nil {
				return nil, err
			}
			return done(nil, s.c.call(ctx, http.MethodDelete, sigma+"/sessions/"+in.ID, nil, nil))
		})
}

type event struct {
	Event     string `json:"event"`
	SessionID string `json:"session_id"`
	Payload   struct {
		SessionID string          `json:"session_id"`
		Text      string          `json:"text"`
		Answer    json.RawMessage `json:"answer"`
		Message   string          `json:"message"`
		Error     string          `json:"error"`
	} `json:"payload"`
}

func (e event) problem() string {
	return or(or(e.Payload.Message, e.Payload.Error), "no reason given")
}

const askTimeout = 4 * time.Minute

func (s *Server) ask(ctx context.Context, in askIn) (any, error) {
	if err := need("question", in.Question); err != nil {
		return nil, err
	}
	if in.Chat != "" {
		if err := needID("chat_id", in.Chat); err != nil {
			return nil, err
		}
	}
	parts := []obj{}
	for i, id := range in.Files {
		d, err := s.c.detail(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		parts = append(parts, obj{"type": "plaud_file_ref", "index": i + 1, "file_id": id, "file_name": d.Node.Name, "mime_type": "rec"})
	}
	ss, err := s.c.current(ctx, "")
	if err != nil {
		return nil, err
	}
	if err := s.c.checkHost(ss.APIBase); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ss.APIBase, "http")+"/sigma-agent/svc/ws/v1/chat",
		&websocket.DialOptions{HTTPClient: &http.Client{CheckRedirect: noRedirect}, Subprotocols: []string{ss.Token},
			HTTPHeader: http.Header{"Origin": {"https://web.plaud.ai"}}})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("Plaud's assistant refused the connection (HTTP %d)", resp.StatusCode)
		}
		return nil, errors.New("Plaud's assistant is not reachable")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20)

	base := obj{"user_id": "", "workspace_id": ss.WorkspaceID, "owner_member_id": ss.MemberID}
	message := func(name, session string, payload obj) obj {
		m := obj{"event": name, "session_id": session, "payload": payload}
		for k, v := range base {
			m[k] = v
		}
		return m
	}
	if err := wsjson.Write(ctx, conn, message("session.start", in.Chat, obj{
		"card_render_v": 3, "capabilities": []string{"card_v2", "html_edit_v2"}, "session_mode": "chat",
		"config": obj{"locale": "en", "timezone": s.c.timezone},
	})); err != nil {
		return nil, errors.New("Plaud's assistant closed the connection")
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Second):
				if wsjson.Write(ctx, conn, obj{"event": "connection.ping"}) != nil {
					return
				}
			}
		}
	}()

	var chat string
	var text strings.Builder
	for {
		var raw json.RawMessage
		if err := wsjson.Read(ctx, conn, &raw); err != nil {
			why := "the connection closed before the answer was complete"
			if ctx.Err() != nil {
				why = "no complete answer in time"
			}
			if chat != "" {
				why += "; plaud_get_chat with chat_id " + chat + " may show it later"
			}
			return nil, errors.New(why)
		}
		var e event
		if json.Unmarshal(raw, &e) != nil {
			continue // an event kind whose payload is not an object
		}
		switch {
		case e.Event == "session.started" && chat == "":
			if chat = or(e.Payload.SessionID, e.SessionID); chat == "" {
				return nil, errors.New("Plaud's assistant did not open a chat")
			}
			m := message("chat.input", chat, obj{"text": in.Question, "parts": parts})
			m["client_turn_id"], m["message_id"] = time.Now().UnixMilli(), dashed(uuidv7(time.Now()))
			if err := wsjson.Write(ctx, conn, m); err != nil {
				return nil, errors.New("Plaud's assistant closed the connection")
			}
		case e.Event == "chat.delta":
			text.WriteString(e.Payload.Text)
		case e.Event == "chat.finish":
			answer := text.String()
			var full string
			if json.Unmarshal(e.Payload.Answer, &full) == nil && full != "" {
				answer = full
			}
			conn.Close(websocket.StatusNormalClosure, "")
			return obj{"chat_id": chat, "answer": strings.TrimSpace(stripRefs(answer))}, nil
		case strings.HasSuffix(e.Event, "error") || strings.HasSuffix(e.Event, "failed"):
			return nil, fmt.Errorf("Plaud's assistant: %s", e.problem())
		}
	}
}
