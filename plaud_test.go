package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func jwt(kind string, n int, exp time.Time) string {
	b, _ := json.Marshal(obj{"wid": "ws_1", "mid": "mem_1", "exp": exp.Unix(), "k": kind, "n": n})
	return "h." + base64.RawURLEncoding.EncodeToString(b) + ".s"
}

type call struct {
	method, path string
	body         obj
}

// fake answers like Plaud: HTTP 200 with a status field, versions that must
// match on writes, and refresh tokens that work once.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	calls    []call
	replies  map[string][]string // "METHOD path" -> data payloads, the last repeats
	files    map[string][]byte
	parts    [][]byte
	valid    string // the workspace token accepted now
	refresh  string // the refresh token accepted now
	renewals int
	chat     http.HandlerFunc // the assistant's websocket
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, replies: map[string][]string{}, files: map[string][]byte{}}
	f.refresh = jwt("refresh", 0, time.Now().Add(720*time.Hour))
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) on(route string, data ...string) { f.replies[route] = data }

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if r.URL.Path == "/sigma-agent/svc/ws/v1/chat" {
		chat, valid := f.chat, f.valid
		f.mu.Unlock()
		if r.Header.Get("Sec-WebSocket-Protocol") != valid || r.URL.RawQuery != "" {
			f.t.Error("the token must travel in the subprotocol only")
		}
		chat(w, r)
		return
	}
	defer f.mu.Unlock()
	if name, ok := strings.CutPrefix(r.URL.Path, "/storage/"); ok {
		if r.Header.Get("Authorization") != "" {
			f.t.Error("the token was sent to storage")
		}
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			f.parts = append(f.parts, b)
			w.Header().Set("ETag", fmt.Sprintf(`"tag%d"`, len(f.parts)))
			return
		}
		w.Write(f.files[name])
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if strings.HasPrefix(r.URL.Path, "/user-app/auth/workspace/refresh/") {
		if token != f.refresh {
			fmt.Fprint(w, `{"status":-420,"msg":"refresh token was used"}`)
			return
		}
		f.renewals++
		f.valid = jwt("ws", f.renewals, time.Now().Add(24*time.Hour))
		f.refresh = jwt("refresh", f.renewals, time.Now().Add(720*time.Hour))
		fmt.Fprintf(w, `{"status":0,"data":{"workspace_token":%q,"refresh_token":%q}}`, f.valid, f.refresh)
		return
	}
	if token != f.valid {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"status":-1,"msg":"unauthorized"}`)
		return
	}
	if r.Header.Get("X-Scope-Id") != "ws_1" || r.Header.Get("App-Platform") != "web" {
		f.t.Errorf("%s: workspace headers are missing", r.URL.Path)
	}
	c := call{method: r.Method, path: r.URL.RequestURI()}
	json.NewDecoder(r.Body).Decode(&c.body)
	f.calls = append(f.calls, c)
	key := r.Method + " " + r.URL.Path
	if r.URL.Path == v4+"/folders/children" || r.URL.Path == v4+"/folders/content" {
		if k := key + "?" + r.URL.Query().Get("node_id") + r.URL.Query().Get("scope"); f.replies[k] != nil {
			key = k
		}
	}
	list := f.replies[key]
	if len(list) == 0 {
		f.t.Errorf("unexpected request %s", key)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if len(list) > 1 {
		f.replies[key] = list[1:]
	}
	if code, ok := strings.CutPrefix(list[0], "HTTP "); ok {
		var n int
		fmt.Sscan(code, &n)
		w.WriteHeader(n)
		return
	}
	if strings.HasPrefix(list[0], `{"status"`) {
		fmt.Fprint(w, list[0])
		return
	}
	fmt.Fprintf(w, `{"status":0,"data":%s}`, list[0])
}

// last returns the body of the latest request to a route.
func (f *fake) last(route string) obj {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		p, _, _ := strings.Cut(f.calls[i].path, "?")
		if f.calls[i].method+" "+p == route {
			return f.calls[i].body
		}
	}
	f.t.Fatalf("no request to %s", route)
	return nil
}

func (f *fake) count(route string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		p, _, _ := strings.Cut(c.path, "?")
		if c.method+" "+p == route {
			n++
		}
	}
	return n
}

func (f *fake) client(dir, seed string) *Client {
	f.t.Helper()
	st, err := openStore(dir, "")
	if err != nil {
		f.t.Fatal(err)
	}
	c := newClient(f.srv.URL, st, seed)
	c.backoff = time.Millisecond
	c.checkHost = func(string) error { return nil }
	return c
}

type rig struct {
	*fake
	s  *Server
	cs *mcp.ClientSession
}

func newRig(t *testing.T) *rig {
	f := newFake(t)
	s := &Server{c: f.client(t.TempDir(), f.refresh)}
	a, b := mcp.NewInMemoryTransports()
	if _, err := s.build().Connect(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &rig{f, s, cs}
}

func (r *rig) call(name string, args obj) (string, bool) {
	r.t.Helper()
	res, err := r.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		r.t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, !res.IsError
}

func (r *rig) ok(name string, args obj, want ...string) string {
	r.t.Helper()
	out, ok := r.call(name, args)
	if !ok {
		r.t.Fatalf("%s failed: %s", name, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			r.t.Errorf("%s: %q is missing in %s", name, w, out)
		}
	}
	return out
}

func (r *rig) fails(name string, args obj, want string) {
	r.t.Helper()
	out, ok := r.call(name, args)
	if ok || !strings.Contains(out, want) {
		r.t.Errorf("%s: want an error with %q, got ok=%v %s", name, want, ok, out)
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if !bytes.Equal(g, w) {
		t.Errorf("%s:\n got %s\nwant %s", what, g, w)
	}
}

const segsJSON = `[{"segment_uid":"a","start_time":0,"end_time":1500,"content":"Hello <Ann>","speaker":"Speaker 1","original_speaker":"Speaker 1","big":12345678901234567},` +
	`{"segment_uid":"b","start_time":61000,"end_time":62000,"content":"Hi","speaker":"Bob","original_speaker":"Speaker 2"}]`

const detailPath = "GET " + v4 + "/files/detail/f_1"

// recording sets up f_1 with the given objects; it lies in its own folder n_w
// inside the ordinary folder n_top.
func (r *rig) recording(types ...string) {
	var z bytes.Buffer
	g := gzip.NewWriter(&z)
	g.Write([]byte(segsJSON))
	g.Close()
	r.files["seg"] = z.Bytes()
	r.files["sum"] = []byte("# Plan\nDo it [](plaud://source?a=1)now")
	r.files["out"] = []byte(`[{"start_time":0,"end_time":1500,"topic":"Greeting"}]`)
	file := map[string]string{summaryObject: "sum", outlineObject: "out", transcriptObject: "seg", polishedObject: "seg", audioObject: "audio"}
	var os []obj
	for i, t := range types {
		os = append(os, obj{"object_id": "o_" + t, "object_type": t, "content_id": "c_" + t, "version_ms": 100 + i,
			"content_url": r.srv.URL + "/storage/" + file[t], "task_status": 1})
	}
	b, _ := json.Marshal(obj{
		"node": obj{"node_id": "n_1", "parent_id": "n_w", "name": "Call", "version_ms": 7,
			"folder": obj{"folder_id": "n_w", "name": "Call"}, "display_folder": obj{"folder_id": "n_top", "name": "Work"}},
		"meta":    obj{"file_id": "f_1", "duration": 62000, "start_time": 1767225600000},
		"objects": os, "task": obj{"in_progress_tasks": []int{}},
	})
	r.on(detailPath, string(b))
	r.on("GET "+v4+"/folders/content?n_w", `{"items":[{"node_id":"n_1","file_id":"f_1","type":2,"file_type":"REC","name":"Call"},{"node_id":"n_note","file_id":"f_note","type":2,"file_type":"MD","name":"Extra"}]}`)
	r.on("GET "+v4+"/nodes/n_w/breadcrumb", `{"items":[{"node_id":"n_top"},{"node_id":"n_w"}]}`)
	r.on("GET "+v4+"/folders/children?n_top", `{"items":[{"node_id":"n_w","type":1,"name":"Call","version_ms":55}]}`)
}

func TestSessionRenewal(t *testing.T) {
	f := newFake(t)
	f.on("GET /x", `{}`)
	dir, seed := t.TempDir(), f.refresh
	c := f.client(dir, seed)
	get := func(c *Client) error { return c.get(t.Context(), "/x", nil, nil) }
	if err := get(c); err != nil {
		t.Fatal(err)
	}
	// The seed is used up; a new process must continue from the saved session.
	if err := get(f.client(dir, seed)); err != nil {
		t.Fatal(err)
	}
	if f.renewals != 1 {
		t.Fatalf("renewed %d times, want 1", f.renewals)
	}
	// A token Plaud rejects early is renewed once and the call repeated.
	f.valid = "revoked"
	if err := get(c); err != nil || f.renewals != 2 {
		t.Fatalf("err=%v renewals=%d", err, f.renewals)
	}
	// Two processes that notice at the same time renew once between them.
	other := f.client(dir, seed)
	if err := get(other); err != nil {
		t.Fatal(err)
	}
	later := func() time.Time { return time.Now().Add(23*time.Hour + 55*time.Minute) }
	c.now, other.now = later, later
	var wg sync.WaitGroup
	for _, x := range []*Client{c, c, other} {
		wg.Go(func() {
			if _, err := x.current(t.Context(), ""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// The fake's new tokens also end within the shifted clock, so each caller
	// renews; none may fail on a refresh token another one has used.

	b, _ := os.ReadFile(filepath.Join(dir, "session.enc"))
	if bytes.Contains(b, []byte("refresh")) || bytes.Contains(b, []byte("ws_1")) {
		t.Error("the session file is readable")
	}
	for _, n := range []string{"session.enc", "key"} {
		if st, err := os.Stat(filepath.Join(dir, n)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", n, st.Mode(), err)
		}
	}
	// A new token in the environment replaces the saved session.
	f.refresh = jwt("refresh", 99, time.Now().Add(time.Hour))
	n := f.renewals
	if err := get(f.client(dir, f.refresh)); err != nil || f.renewals != n+1 {
		t.Errorf("new seed: err=%v renewals=%d", err, f.renewals)
	}
}

func TestSessionErrors(t *testing.T) {
	f := newFake(t)
	if err := f.client(t.TempDir(), "").get(t.Context(), "/x", nil, nil); err != errNoSession {
		t.Errorf("no session: %v", err)
	}
	if err := f.client(t.TempDir(), "junk").get(t.Context(), "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "PLAUD_REFRESH_TOKEN") {
		t.Errorf("junk seed: %v", err)
	}
	used := jwt("old", 1, time.Now())
	err := f.client(t.TempDir(), used).get(t.Context(), "/x", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "sign in again") || strings.Contains(err.Error(), used) {
		t.Errorf("used seed: %v", err)
	}
	for _, h := range []string{"http://api.plaud.ai", "https://plaud.ai.evil.com", "https://evilplaud.ai", "https://a@evil.com/plaud.ai", "https://x:y@api.plaud.ai"} {
		if checkPlaudHost(h) == nil {
			t.Errorf("%s was accepted", h)
		}
	}
	if err := checkPlaudHost(defaultAPIBase); err != nil {
		t.Error(err)
	}
}

func TestEmailLogin(t *testing.T) {
	user := jwt("user", 1, time.Now().Add(time.Hour))
	ws := jwt("ws", 1, time.Now().Add(24*time.Hour))
	mux := http.NewServeMux()
	var srv *httptest.Server
	sent := 0
	mux.HandleFunc("POST /auth/otp-send-code", func(w http.ResponseWriter, r *http.Request) {
		if sent++; sent == 1 {
			fmt.Fprintf(w, `{"status":-302,"data":{"domains":{"api":%q}}}`, srv.URL)
			return
		}
		fmt.Fprint(w, `{"status":0,"token":"handle"}`)
	})
	mux.HandleFunc("POST /auth/otp-login", func(w http.ResponseWriter, r *http.Request) {
		var b obj
		json.NewDecoder(r.Body).Decode(&b)
		if b["code"] != "123456" || b["token"] != "handle" {
			fmt.Fprint(w, `{"status":-5,"msg":"wrong code"}`)
			return
		}
		fmt.Fprintf(w, `{"status":0,"access_token":%q,"refresh_token":"ur"}`, user)
	})
	mux.HandleFunc("GET /team-app/workspaces/list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":0,"data":{"workspaces":[{"workspace_id":"ws_team","workspace_type":"1"},{"workspace_id":"ws_1","workspace_type":"0"}]}}`)
	})
	mux.HandleFunc("POST /user-app/auth/workspace/token/ws_1", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+user {
			t.Error("wrong user token")
		}
		fmt.Fprintf(w, `{"status":0,"data":{"workspace_token":%q}}`, ws)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	r := newRig(t)
	r.s.c.loginBase = srv.URL
	r.fails("plaud_login_verify", obj{"code": "1"}, "plaud_login_send_code first")
	r.ok("plaud_login_send_code", obj{"email": "a@example.com"})
	r.fails("plaud_login_verify", obj{"code": "1"}, "wrong code")
	r.ok("plaud_login_verify", obj{"code": "123456"}, "Signed in")
	out := r.ok("plaud_session", nil, `"signed_in":true`, "ws_1")
	if strings.Contains(out, ws) || strings.Contains(out, user) {
		t.Error("the session tool shows a token")
	}
	r.ok("plaud_logout", nil)
	if s, _ := r.s.c.store.load(); s != nil {
		t.Error("the session survived logout")
	}
}

func TestRetries(t *testing.T) {
	r := newRig(t)
	r.on("GET /x", "HTTP 503", "HTTP 429", `{"a":1}`)
	if err := r.s.c.get(t.Context(), "/x", nil, nil); err != nil || r.count("GET /x") != 3 {
		t.Errorf("read: %v after %d", err, r.count("GET /x"))
	}
	r.on("POST /x", "HTTP 503", `{}`)
	if err := r.s.c.post(t.Context(), "/x", obj{}, nil); err == nil || r.count("POST /x") != 1 {
		t.Errorf("a write was repeated: %v, %d calls", err, r.count("POST /x"))
	}
}

func TestReading(t *testing.T) {
	r := newRig(t)
	r.on("GET "+v4+"/recordings/all",
		`{"items":[{"node_id":"n_1","file_id":"f_1","type":2,"name":"A","duration_ms":61000,"created_at_show_ms":1767225600000}],"next_cursor":"c2"}`,
		`{"items":[{"node_id":"n_2","file_id":"f_2","type":2,"name":"B"}],"next_cursor":"c3"}`)
	r.ok("plaud_list_recordings", obj{"limit": 2}, `"f_1"`, `"f_2"`, "00:01:01", "2026-01-01T00:00:00Z", `"next_cursor":"c3"`)
	if !strings.Contains(r.calls[len(r.calls)-1].path, "cursor=c2") {
		t.Error("the second page was not asked for by cursor")
	}
	r.recording(audioObject, transcriptObject, polishedObject, summaryObject, outlineObject)
	r.ok("plaud_get_recording", obj{"recording_id": "f_1"}, `"transcript":true`, `"summary":true`, `"f_note"`, `"Work"`)
	r.ok("plaud_get_transcript", obj{"recording_id": "f_1"}, "[00:00:00] Speaker 1: Hello <Ann>\n[00:01:01] Bob: Hi")
	r.ok("plaud_get_transcript", obj{"recording_id": "f_1", "format": "srt"}, "1\n00:00:00,000 --> 00:00:01,500\nSpeaker 1: Hello <Ann>\n\n2\n")
	r.ok("plaud_get_transcript", obj{"recording_id": "f_1", "format": "md"}, "# Call", "**Bob** (00:01:01)")
	if out := r.ok("plaud_get_transcript", obj{"recording_id": "f_1", "format": "json", "from_seconds": 30}, `"line":1`); strings.Contains(out, "Hello") {
		t.Error("from_seconds was ignored")
	}
	r.fails("plaud_get_transcript", obj{"recording_id": "f_1", "format": "doc"}, "unknown format")
	r.fails("plaud_get_transcript", obj{"recording_id": "../x"}, "must start with f_")
	if out := r.ok("plaud_get_notes", obj{"recording_id": "f_1"}, "Do it now", `"topic":"Greeting"`); strings.Contains(out, "plaud://") {
		t.Error("internal links are left in the summary")
	}
	r.ok("plaud_get_audio_url", obj{"recording_id": "f_1"}, "/storage/audio")

	r.on("POST "+v4+"/files/export", `{"download_url":"https://x/y"}`)
	r.ok("plaud_export", obj{"recording_id": "f_1", "what": "transcript", "format": "docx", "without_speakers": true}, "https://x/y", "Call.docx")
	b := r.last("POST " + v4 + "/files/export")
	same(t, "export", []any{b["prompt_type"], b["to_format"], b["with_timestamp"], b["with_speaker"], b["create_time"], len(b["content"].([]any))},
		[]any{"trans", "DOCX", 1, 0, "2026-01-01 00:00:00", 2})
	r.ok("plaud_export", obj{"recording_id": "f_1", "what": "summary", "format": "pdf"})
	same(t, "summary export", r.last("POST " + v4 + "/files/export")["content"], "# Plan\nDo it now")

	r.recording(audioObject)
	r.fails("plaud_get_transcript", obj{"recording_id": "f_1"}, "no transcript yet")
	r.fails("plaud_get_notes", obj{"recording_id": "f_1"}, "no summary yet")
}

func TestEditing(t *testing.T) {
	r := newRig(t)
	r.recording(transcriptObject, polishedObject, summaryObject)
	save := "PATCH " + v4 + "/files/update/content/f_1"
	r.on(save, `{"version_ms":1}`)
	r.ok("plaud_edit_transcript", obj{"recording_id": "f_1", "edits": []obj{{"line": 0, "text": "Hey & <Eve>"}}, "find": "Hi", "replace": "Bye"}, `"lines_changed":2`)
	b := r.last(save)
	same(t, "target", []any{b["object_id"], b["content_id"], b["origin_version"]}, []any{"o_POLISHED_TRANSCRIPT", "c_POLISHED_TRANSCRIPT", 101})
	content := b["content"].(string)
	for _, want := range []string{"Hey & <Eve>", "Bye", `"segment_uid":"a"`, "12345678901234567"} {
		if !strings.Contains(content, want) {
			t.Errorf("%q is missing in the saved transcript %s", want, content)
		}
	}
	r.fails("plaud_edit_transcript", obj{"recording_id": "f_1", "edits": []obj{{"line": 9, "text": "x"}}}, "between 0 and 1")
	r.fails("plaud_edit_transcript", obj{"recording_id": "f_1", "find": "zzz"}, "not found")

	names := "POST " + v4 + "/speaker/names"
	r.on(names, `{"accepted":1}`)
	n := r.count(save)
	r.ok("plaud_rename_speaker", obj{"recording_id": "f_1", "from": "Bob", "to": "Robert"}, `"lines_changed":1`)
	if r.count(save) != n+2 {
		t.Error("both transcripts must be saved")
	}
	if c := r.last(save)["content"].(string); !strings.Contains(c, `"speaker":"Robert"`) || !strings.Contains(c, `"original_speaker":"Speaker 2"`) {
		t.Error(c)
	}
	r.fails("plaud_rename_speaker", obj{"recording_id": "f_1", "from": "Zed", "to": "X"}, "no lines by")

	r.ok("plaud_edit_summary", obj{"recording_id": "f_1", "markdown": "new"})
	same(t, "summary", r.last(save)["object_id"], "o_SUMMARY")
	r.on(save, `{"status":-1800313,"msg":"version conflict"}`)
	r.fails("plaud_edit_summary", obj{"recording_id": "f_1", "markdown": "new"}, "call the tool again")

	r.on("PATCH "+v4+"/nodes/rename/n_1", `{}`)
	r.ok("plaud_rename_recording", obj{"recording_id": "f_1", "name": "New"})
	same(t, "rename", r.last("PATCH "+v4+"/nodes/rename/n_1"), obj{"name": "New", "origin_version": 7})
}

func TestJobs(t *testing.T) {
	r := newRig(t)
	r.recording(audioObject, transcriptObject, polishedObject, summaryObject)
	r.fails("plaud_transcribe", obj{"recording_id": "f_1"}, "already has a transcript")
	trans := "POST " + v4 + "/tasks/trans-sum"
	r.on(trans, `{"task_id":"t_1"}`)
	r.ok("plaud_transcribe", obj{"recording_id": "f_1", "redo": true, "language": "ru", "summary_language": "en"}, "t_1")
	b := r.last(trans)
	same(t, "transcribe", []any{b["file_id"], b["force_reload"], b["language"], b["summary_language"], b["summary_verbosity"], b["ppc_status"]},
		[]any{"f_1", true, "ru", "en", "medium", 1})

	retry := "POST " + v4 + "/tasks/summary-change-retry"
	r.on(retry, `{"task_id":"t_2"}`)
	r.ok("plaud_summarize", obj{"recording_id": "f_1", "instruction": "short", "detail": "low"}, "t_2")
	b = r.last(retry)
	same(t, "summarize", []any{b["custom_instruction"], b["summary_verbosity"], b["use_polished_transcript"]}, []any{"short", "low", true})
	r.fails("plaud_summarize", obj{"recording_id": "f_1", "template_id": "x"}, "template_type")
	r.fails("plaud_summarize", obj{"recording_id": "f_1", "detail": "huge"}, "low, medium or high")

	note := "POST " + v4 + "/tasks/template-note"
	r.on(note, `{"task_id":"t_3","note_file_id":"f_n"}`)
	r.ok("plaud_add_note", obj{"recording_id": "f_1", "name": "Minutes", "template_id": "x", "template_type": "custom"}, "t_3", `"note_id":"f_n"`)
	same(t, "note", r.last(note)["template_name"], "Minutes")

	trim := "POST " + v4 + "/audio/trim"
	r.on(trim, `{"task_id":"t_4","target_file_id":"f_cut"}`)
	r.ok("plaud_trim_audio", obj{"recording_id": "f_1", "keep": []obj{{"start_seconds": 1.5, "end_seconds": 62.4}}}, "f_cut")
	same(t, "trim", r.last(trim)["segments"], []obj{{"start_ms": 1500, "end_ms": 62000}})
	r.fails("plaud_trim_audio", obj{"recording_id": "f_1", "keep": []obj{{"start_seconds": 5, "end_seconds": 100}}}, "outside the recording")

	merge := "POST " + v4 + "/tasks/audio-merge"
	r.on(merge, `{"task_id":"t_5","file_id":"f_m"}`)
	r.on("GET "+v4+"/files/detail/f_2", `{"node":{"node_id":"n_2","parent_id":"n_top","folder":{"folder_id":"n_top"},"display_folder":{"folder_id":"n_top"}}}`)
	r.on("GET "+v4+"/files/detail/f_3", `{"node":{"node_id":"n_3","display_folder":{"folder_id":"n_else"}}}`)
	r.ok("plaud_merge_recordings", obj{"recording_ids": []string{"f_1", "f_2"}, "name": "Both"}, "f_m")
	same(t, "merge", r.last(merge)["target_node_id"], "n_top")
	r.fails("plaud_merge_recordings", obj{"recording_ids": []string{"f_1", "f_3"}, "name": "Both"}, "same folder")

	r.on("GET "+v4+"/task-status/t_1", `{"task_status":0,"task_type":"x","task_stage":[{"code":"a","state":"done"},{"code":"b","state":"doing"}]}`, `{"task_status":1}`, `{"task_status":3}`)
	r.ok("plaud_task_status", obj{"task_id": "t_1"}, `"running"`, `"stage":"b"`)
	r.ok("plaud_task_status", obj{"task_id": "t_1"}, `"done"`)
	r.ok("plaud_task_status", obj{"task_id": "t_1"}, `"failed"`)

	r.recording(audioObject, transcriptObject)
	r.on("POST "+v4+"/tasks/summary", `{"task_id":"t_6"}`)
	r.ok("plaud_summarize", obj{"recording_id": "f_1"}, "t_6")
}

func TestFolders(t *testing.T) {
	r := newRig(t)
	r.recording()
	trash, move, restore := "DELETE "+v4+"/nodes/trash", "POST "+v4+"/nodes/move", "POST "+v4+"/nodes/restore"
	r.on(trash, `{"items":[{"node_id":"n_w","type":1,"name":"Call"}],"failed":[]}`)
	r.ok("plaud_trash", obj{"ids": []string{"f_1"}}, `"trashed"`)
	same(t, "a recording goes with its own folder", r.last(trash),
		obj{"items": []obj{{"node_id": "n_w", "origin_version": 55}}, "enable_move_parent_to_trash": false})

	// Shared with another recording, the folder stays where it is.
	r.on("GET "+v4+"/folders/content?n_w", `{"items":[{"node_id":"n_1","type":2,"file_type":"REC"},{"node_id":"n_2","type":2,"file_type":"REC"}]}`)
	r.on(move, `{"items":[{"node_id":"n_1","file_id":"f_1"}]}`)
	r.on("GET "+v4+"/folders/children?root", `{"items":[{"node_id":"n_imp","type":1,"system_folder_type":2,"name":"Import"},{"node_id":"n_rec","type":1,"system_folder_type":1,"name":"Recordings"},{"node_id":"n_top","type":1,"name":"Work","version_ms":9}]}`)
	r.ok("plaud_move", obj{"ids": []string{"f_1"}}, `"moved"`)
	same(t, "move", r.last(move), obj{"target_node_id": "n_rec", "items": []obj{{"node_id": "n_1", "origin_version": 7}}, "enable_move_parent_to_trash": false})
	r.on(move, `{"items":[],"failed":[{"node_id":"n_1","name":"Call","error_message":"no space"}]}`)
	r.fails("plaud_move", obj{"ids": []string{"f_1"}, "target_folder_id": "n_top"}, "Call: no space")

	r.on("GET "+v4+"/nodes/n_imp/breadcrumb", `{"items":[{"node_id":"n_imp"}]}`)
	r.fails("plaud_trash", obj{"ids": []string{"n_imp"}}, "system folder")
	r.fails("plaud_trash", obj{"ids": []string{}}, "give 1-50 ids")
	r.fails("plaud_trash", obj{"ids": []string{"x"}}, "is not a recording")

	r.on("GET "+v4+"/folders/content?trash", `{"items":[{"node_id":"n_w","type":1,"name":"Call","version_ms":60,"trashed_at_ms":1767225600000}]}`)
	r.on(restore, `{"items":[{"node_id":"n_w","type":1,"name":"Call"}]}`)
	r.ok("plaud_list_trash", nil, `"trashed":"2026-01-01`)
	r.ok("plaud_restore", obj{"ids": []string{"n_w"}}, `"restored"`)
	same(t, "restore", r.last(restore), obj{"items": []obj{{"node_id": "n_w", "origin_version": 60}}})
	r.fails("plaud_restore", obj{"ids": []string{"f_9"}}, "not in the trash")

	r.on("POST "+v4+"/nodes/folder", `{"items":[{"node_id":"n_new","name":"X"}]}`)
	r.ok("plaud_create_folder", obj{"name": "X"}, "n_new")
	r.on("GET "+v4+"/nodes/n_top/breadcrumb", `{"items":[{"node_id":"n_top"}]}`)
	r.on("PATCH "+v4+"/nodes/rename/n_top", `{}`)
	r.ok("plaud_rename_folder", obj{"folder_id": "n_top", "name": "Y"})
	same(t, "rename folder", r.last("PATCH "+v4+"/nodes/rename/n_top"), obj{"name": "Y", "origin_version": 9})
	r.ok("plaud_list_folder", nil, "n_rec")
}

func TestSearch(t *testing.T) {
	r := newRig(t)
	p := "POST /search-app/v4/search"
	r.on(p, `{"total":1,"list":[{"node_id":"n_1","file_id":"f_1","name":"Call","object":{"object_type":"SUMMARY","content":"x [](plaud://a)y"}}]}`)
	r.ok("plaud_search", obj{"query": "x", "from_date": "2026-01-01", "to_date": "2026-01-01", "kind": "Recordings"}, `"total":1`, "x y")
	b := r.last(p)
	same(t, "dates", []any{b["date_from"], b["date_to"]}, []any{1767225600000, 1767311999999})
	r.fails("plaud_search", obj{"query": "x", "from_date": "tomorrow"}, "2026-01-31")
}

func TestSettings(t *testing.T) {
	r := newRig(t)
	r.on("GET /user-app/profile/workspace/me", `{"kvs":{"autoflow":{"rules":[{"id":"r1","name":"Old","source_type":"user","enabled":true,"created_at":5,"then":{"template_id":"tpl","ai_model":"auto"},"conditions":{"words":["a"]}}]},"auto_rule":{"language":"auto"}}}`)
	r.on("PUT "+v4+"/autoflow/rules/r1", `{}`)
	r.on("POST "+v4+"/autoflow/rules", `{"rule":{"id":"r2"}}`)
	r.on("DELETE "+v4+"/autoflow/rules/r1", `null`)
	r.ok("plaud_list_rules", nil, `"r1"`, `"default_rule"`)
	r.ok("plaud_update_rule", obj{"rule_id": "r1", "enabled": false, "max_minutes": 10})
	same(t, "a changed rule keeps its other fields", r.last("PUT "+v4+"/autoflow/rules/r1"), obj{"id": "r1", "name": "Old", "source_type": "user",
		"enabled": false, "created_at": 5, "then": obj{"template_id": "tpl", "ai_model": "auto"},
		"conditions": obj{"words": []string{"a"}, "duration_to_ms": 600000}, "email": obj{}})
	r.fails("plaud_update_rule", obj{"rule_id": "zz", "name": "x"}, "no rule")
	r.ok("plaud_create_rule", obj{"name": "New", "email_to": "a@example.com"}, "r2")
	b := r.last("POST " + v4 + "/autoflow/rules")
	same(t, "rule email", b["email"], obj{"enabled": true, "to": "a@example.com", "attach_summary": true, "attach_transcript": true})
	r.ok("plaud_delete_rule", obj{"rule_id": "r1"})

	r.on("GET "+v4+"/hotwords/list", `{"items":[{"id":"hw_1","word":"Plaud","replaced_word":"Plod","language":"en"}],"total":1}`)
	r.on("PATCH "+v4+"/hotwords/update/hw_1", `{}`)
	r.on("POST "+v4+"/hotwords/add", `{}`)
	r.on("POST "+v4+"/hotwords/delete", `{}`)
	r.ok("plaud_list_vocabulary", nil, "Plod")
	r.ok("plaud_add_word", obj{"word": "Plaud"})
	r.ok("plaud_update_word", obj{"word_id": "hw_1", "word": "PLAUD"})
	same(t, "word", r.last("PATCH "+v4+"/hotwords/update/hw_1"), obj{"word": "PLAUD", "replaced_word": "Plod", "language": "en", "term_type": ""})
	r.ok("plaud_delete_words", obj{"word_ids": []string{"hw_1"}})

	r.on("GET /ai/customtemplates", `[{"id":"tp1","name":"Mine","content":"Do"}]`)
	r.on("PATCH /ai/customtemplates/tp1", `{}`)
	r.on("POST /ai/customtemplates", `{"id":"tp2"}`)
	r.on("DELETE /ai/customtemplates/tp1", `null`)
	r.ok("plaud_list_templates", nil, "Mine")
	r.ok("plaud_update_template", obj{"template_id": "tp1", "name": "Ours"})
	same(t, "template", r.last("PATCH /ai/customtemplates/tp1"), obj{"name": "Ours", "content": "Do"})
	r.ok("plaud_create_template", obj{"name": "N", "content": "C"}, "tp2")
	r.fails("plaud_create_template", obj{"name": "N", "content": strings.Repeat("я", maxTemplate+1)}, "the limit is")
	r.ok("plaud_delete_template", obj{"template_id": "tp1"})
	r.on("POST /summary/community/search", `[]`)
	r.ok("plaud_search_templates", obj{"query": "x"})
	r.on("POST /summary/community/templates/detail", `{}`)
	r.ok("plaud_get_template", obj{"template_id": "a", "template_type": "official"})

	r.on("GET "+v4+"/speaker/names", `{"items":[]}`)
	r.ok("plaud_list_speakers", nil)
	r.on("GET "+v4+"/unread/files", `{"items":[]}`)
	r.ok("plaud_list_unread", nil)
	r.on("GET /mem-app/v4/credits/overview", `{"credits":1}`)
	r.on("GET /ai/trans-status", `{"status":-9,"msg":"off"}`)
	r.on("GET /device-app/device/list", `[]`)
	r.ok("plaud_account", nil, `"credits":{"credits":1}`, "off")
	r.on("GET /summary/v4/models/config", `[]`)
	r.on("GET /others/language_list", `[]`)
	r.ok("plaud_options", nil)
}

func (r *rig) acceptUpload(parts int) {
	var urls []string
	for i := range parts {
		urls = append(urls, fmt.Sprintf("%s/storage/part%d", r.srv.URL, i))
	}
	b, _ := json.Marshal(obj{"upload_id": "up_1", "part_urls": urls, "total_chunks": parts})
	r.on("POST "+v4+"/upload/create", string(b))
	r.on("POST "+v4+"/upload/merge-part", `{}`)
	r.on("POST "+v4+"/upload/confirm-audio-web", `{"file_id":"f_done"}`)
	r.on("POST "+v4+"/upload/confirm-file-web", `{"file_id":"f_doc"}`)
}

func TestUpload(t *testing.T) {
	r := newRig(t)
	r.fails("plaud_upload", obj{"file_path": "a.mp3"}, "turned off")
	dir := t.TempDir()
	r.s.localDir = dir
	data := bytes.Repeat([]byte("0123456789"), partSize/10+7)
	os.WriteFile(filepath.Join(dir, "a.mp3"), data, 0o600)
	r.acceptUpload(2)
	r.ok("plaud_upload", obj{"file_path": "a.mp3", "recorded_at": "2026-01-01T01:00:00+01:00"}, "f_done")
	if !bytes.Equal(bytes.Join(r.parts, nil), data) || len(r.parts[0]) != partSize {
		t.Error("the uploaded parts differ from the file")
	}
	same(t, "create", r.last("POST "+v4+"/upload/create"), obj{"file_name": "a", "file_size": len(data), "file_type": "audio/mpeg", "file_extension": "mp3"})
	same(t, "merge", r.last("POST "+v4+"/upload/merge-part"), obj{"upload_id": "up_1", "parts": []obj{{"part_number": 1, "etag": "tag1"}, {"part_number": 2, "etag": "tag2"}}})
	b := r.last("POST " + v4 + "/upload/confirm-audio-web")
	same(t, "confirm", []any{b["start_time"], b["scene_source"], b["file_name"]}, []any{1767225600000, 101, "a"})
	if id := b["file_id"].(string); !strings.HasPrefix(id, fmt.Sprintf("f_%012x7", 1767225600000)) || len(id) != 34 {
		t.Errorf("file id %s", id)
	}

	r.acceptUpload(1)
	r.ok("plaud_upload", obj{"text": "# Hi", "file_name": "note.md"}, "f_doc")
	r.fails("plaud_upload", obj{"text": "x", "file_name": "a.exe"}, "cannot import")
	r.fails("plaud_upload", obj{"text": "x"}, "file_name is needed")
	r.fails("plaud_upload", obj{"text": "x", "file_path": "a.mp3"}, "exactly one")

	secret := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(secret, []byte("s"), 0o600)
	os.Symlink(secret, filepath.Join(dir, "link.txt"))
	for _, p := range []string{secret, "../secret.txt", "link.txt"} {
		if _, ok := r.call("plaud_upload", obj{"file_path": p}); ok {
			t.Errorf("%s was read from outside the upload directory", p)
		}
	}

	r.recording(audioObject)
	r.ok("plaud_attach_file", obj{"recording_id": "f_1", "text": "a,b", "file_name": "t.csv"}, "f_doc")
	same(t, "attach", r.last("POST " + v4 + "/upload/confirm-file-web")["target_node_id"], "n_w")
	r.fails("plaud_attach_file", obj{"recording_id": "f_1", "text": strings.Repeat("a", 2<<20+1), "file_name": "t.txt"}, "too large")
}

func TestConvert(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	r := newRig(t)
	r.s.localDir = t.TempDir()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=d=1", filepath.Join(r.s.localDir, "a.wav")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	r.acceptUpload(1)
	r.ok("plaud_upload", obj{"file_path": "a.wav"}, "f_done")
	same(t, "type", r.last("POST " + v4 + "/upload/create")["file_type"], "audio/mpeg")
	os.WriteFile(filepath.Join(r.s.localDir, "b.wav"), []byte("not audio"), 0o600)
	r.fails("plaud_upload", obj{"file_path": "b.wav"}, "could not be converted")
}

func TestFetchGuard(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:443": false, "10.0.0.1:443": false, "192.168.1.1:443": false, "169.254.169.254:443": false, "100.64.1.1:443": false,
		"[::1]:443": false, "[fd00::1]:443": false, "[::ffff:10.0.0.1]:443": false, "0.0.0.0:443": false, "8.8.8.8:443": true,
	} {
		if (publicOnly("tcp", addr, nil) == nil) != ok {
			t.Errorf("%s: allowed=%v", addr, !ok)
		}
	}
	for _, u := range []string{"http://example.com/a.mp3", "file:///etc/passwd", "https://127.0.0.1/a.mp3"} {
		if _, _, err := fetch(t.Context(), u); err == nil {
			t.Errorf("%s was fetched", u)
		}
	}
	if attachmentName(`attachment; filename="../../x.mp3"`) != "x.mp3" {
		t.Error("attachment name")
	}
}

func TestAsk(t *testing.T) {
	r := newRig(t)
	r.recording(audioObject)
	var mode atomic.Value
	mode.Store("ok")
	r.mu.Lock()
	r.chat = func(w http.ResponseWriter, q *http.Request) {
		c, err := websocket.Accept(w, q, &websocket.AcceptOptions{Subprotocols: []string{q.Header.Get("Sec-WebSocket-Protocol")}, InsecureSkipVerify: true})
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		ctx := q.Context()
		var m obj
		wsjson.Read(ctx, c, &m)
		if m["event"] != "session.start" || m["workspace_id"] != "ws_1" || m["owner_member_id"] != "mem_1" {
			t.Errorf("start: %v", m)
		}
		wsjson.Write(ctx, c, obj{"event": "session.started", "payload": obj{"session_id": "s_1"}})
		wsjson.Read(ctx, c, &m)
		p := m["payload"].(obj)
		if m["event"] != "chat.input" || m["session_id"] != "s_1" || p["text"] != "What?" || p["parts"].([]any)[0].(obj)["file_id"] != "f_1" {
			t.Errorf("input: %v", m)
		}
		wsjson.Write(ctx, c, obj{"event": "agent.stage", "payload": "thinking"})
		wsjson.Write(ctx, c, obj{"event": "chat.delta", "payload": obj{"sequence": 1, "text": "Al"}})
		switch mode.Load() {
		case "cut":
			return
		case "error":
			wsjson.Write(ctx, c, obj{"event": "chat.error", "payload": obj{"message": "no credits"}})
			return
		}
		wsjson.Write(ctx, c, obj{"event": "chat.delta", "payload": obj{"sequence": 2, "text": "l good"}})
		wsjson.Write(ctx, c, obj{"event": "chat.finish", "payload": obj{"answer": obj{"cards": 1}}})
		c.Read(ctx)
	}
	r.mu.Unlock()
	args := obj{"question": "What?", "recording_ids": []string{"f_1"}}
	r.ok("plaud_ask", args, `"answer":"All good"`, `"chat_id":"s_1"`)
	mode.Store("cut")
	r.fails("plaud_ask", args, "s_1")
	mode.Store("error")
	r.fails("plaud_ask", args, "no credits")

	r.on("GET "+sigma+"/sessions/s_1/history", `{"messages":[{"role":"user","content":"What?"},{"role":"assistant","content":"All [](plaud://x)good"}]}`)
	r.ok("plaud_get_chat", obj{"chat_id": "s_1"}, "All good")
	r.on("GET "+sigma+"/sessions/grouped", `{"recents":{}}`)
	r.ok("plaud_list_chats", nil)
	r.on("DELETE "+sigma+"/sessions/s_1", `null`)
	r.ok("plaud_delete_chat", obj{"chat_id": "s_1"})
	r.fails("plaud_get_chat", obj{"chat_id": "../x"}, "malformed")
}

func TestToolList(t *testing.T) {
	r := newRig(t)
	res, err := r.cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	readme, _ := os.ReadFile("README.md")
	for _, x := range res.Tools {
		if x.Annotations == nil || x.Description == "" {
			t.Errorf("%s has no description or annotations", x.Name)
		}
		if !strings.Contains(string(readme), "`"+x.Name+"`") {
			t.Errorf("%s is missing in README.md", x.Name)
		}
	}
	t.Logf("%d tools", len(res.Tools))
}
