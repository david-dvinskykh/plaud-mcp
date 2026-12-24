package main

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type emailIn struct {
	Email string `json:"email" jsonschema:"email address of the Plaud account"`
}

type codeIn struct {
	Code string `json:"code" jsonschema:"the one-time code from the email"`
}

func (s *Server) registerSession(srv *mcp.Server) {
	tool(srv, "plaud_session", "Show whether the server is signed in to Plaud, which workspace it uses and until when the session can renew itself.", readOnly,
		func(ctx context.Context, _ noArgs) (any, error) {
			ss, err := s.c.current(ctx, "")
			if errors.Is(err, errNoSession) {
				return obj{"signed_in": false, "how": err.Error()}, nil
			}
			if err != nil {
				return nil, err
			}
			out := obj{"signed_in": true, "workspace_id": ss.WorkspaceID, "api": ss.APIBase, "token_expires": ss.Expires.UTC()}
			if !ss.RefreshExpires.IsZero() {
				out["renewable_until"] = ss.RefreshExpires.UTC()
			}
			return out, nil
		})
	tool(srv, "plaud_login_send_code", "Ask Plaud to email a one-time sign-in code. Only for accounts created with an email address: for an account created with Google or Apple this opens a different, empty account, so set PLAUD_REFRESH_TOKEN instead.", adding,
		func(ctx context.Context, in emailIn) (any, error) {
			if err := need("email", in.Email); err != nil {
				return nil, err
			}
			base, handle, err := s.c.sendCode(ctx, in.Email)
			if err != nil {
				return nil, err
			}
			s.loginMu.Lock()
			s.loginBase, s.loginHandle = base, handle
			s.loginMu.Unlock()
			return "Plaud sent a code. Pass it to plaud_login_verify.", nil
		})
	tool(srv, "plaud_login_verify", "Finish signing in with the code from the email. Replaces the current session.", changing,
		func(ctx context.Context, in codeIn) (any, error) {
			if err := need("code", in.Code); err != nil {
				return nil, err
			}
			s.loginMu.Lock()
			defer s.loginMu.Unlock()
			if s.loginHandle == "" {
				return nil, errors.New("call plaud_login_send_code first")
			}
			if err := s.c.verifyCode(ctx, s.loginBase, s.loginHandle, in.Code); err != nil {
				return nil, err
			}
			s.loginHandle = ""
			return "Signed in to Plaud.", nil
		})
	tool(srv, "plaud_logout", "Forget the saved Plaud session on this server. If PLAUD_REFRESH_TOKEN is set, the next call starts from it again, and that fails once the token has been used.", changing,
		func(context.Context, noArgs) (any, error) {
			if err := s.c.logout(); err != nil {
				return nil, err
			}
			return "The saved session is gone.", nil
		})
}
