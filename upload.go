package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	partSize       = 5 << 20
	maxUpload      = 2 << 30
	sceneWebImport = 101
)

// importTypes are the formats Plaud's web import takes as they are. Other
// audio goes through ffmpeg first.
var importTypes = map[string]string{
	"mp3": "audio/mpeg", "ogg": "audio/ogg", "opus": "audio/opus",
	"txt": "text/plain", "md": "text/markdown", "pdf": "application/pdf",
}

var transcoded = map[string]bool{"wav": true, "m4a": true, "aac": true, "flac": true, "mp4": true, "mov": true, "webm": true,
	"mkv": true, "wma": true, "amr": true, "3gp": true, "aiff": true, "aif": true, "oga": true, "caf": true}

var attachTypes = map[string]string{
	"pdf": "application/pdf", "doc": "application/msword",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xls":  "application/vnd.ms-excel",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"ppt":  "application/vnd.ms-powerpoint",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"txt":  "text/plain", "md": "text/markdown", "csv": "text/csv",
	"png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg",
}

type sourceIn struct {
	URL  string `json:"file_url,omitempty" jsonschema:"public https link to the file, e.g. a download link"`
	Path string `json:"file_path,omitempty" jsonschema:"path on the server, inside its upload directory"`
	Text string `json:"text,omitempty" jsonschema:"content of a txt or md file, instead of a link"`
	Name string `json:"file_name,omitempty" jsonschema:"file name with extension; needed with text and when the link does not show it"`
}

type uploadIn struct {
	sourceIn
	Title    string `json:"title,omitempty" jsonschema:"name in Plaud, default the file name"`
	Recorded string `json:"recorded_at,omitempty" jsonschema:"when it was recorded, RFC 3339, default now"`
}

type attachIn struct {
	ID string `json:"recording_id" jsonschema:"recording id, starts with f_"`
	sourceIn
}

// source is a local copy of the file to send.
type source struct {
	path, name, ext string
	size            int64
	temp            bool
}

func (f *source) close() {
	if f.temp {
		os.Remove(f.path)
	}
}

func (s *Server) open(ctx context.Context, in sourceIn) (*source, error) {
	n := 0
	for _, v := range []string{in.URL, in.Path, in.Text} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		return nil, errors.New("give exactly one of file_url, file_path and text")
	}
	f := &source{}
	switch {
	case in.Path != "":
		p, err := s.localPath(in.Path)
		if err != nil {
			return nil, err
		}
		f.path, f.name = p, or(in.Name, filepath.Base(p))
	case in.Text != "":
		if in.Name == "" {
			return nil, errors.New("file_name is needed with text, e.g. notes.md")
		}
		p, err := spool(strings.NewReader(in.Text))
		if err != nil {
			return nil, err
		}
		f.path, f.name, f.temp = p, in.Name, true
	default:
		p, name, err := fetch(ctx, in.URL)
		if err != nil {
			return nil, err
		}
		f.path, f.name, f.temp = p, or(in.Name, name), true
	}
	f.name = filepath.Base(f.name)
	f.ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(f.name), "."))
	return f, f.stat()
}

func (f *source) stat() error {
	st, err := os.Stat(f.path)
	if err == nil && !st.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err == nil && st.Size() == 0 {
		err = errors.New("the file is empty")
	}
	if err == nil && st.Size() > maxUpload {
		err = errors.New("the file is larger than 2 GiB")
	}
	if err != nil {
		f.close()
		return err
	}
	f.size = st.Size()
	return nil
}

// localPath keeps file_path inside PLAUD_LOCAL_DIR, links included.
func (s *Server) localPath(p string) (string, error) {
	if s.localDir == "" {
		return "", errors.New("local files are turned off on this server; use file_url")
	}
	root, err := filepath.EvalSymlinks(s.localDir)
	if err != nil {
		return "", errors.New("the server's upload directory is not available")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", errors.New("the file was not found")
	}
	if rel, err := filepath.Rel(root, real); err != nil || !filepath.IsLocal(rel) {
		return "", errors.New("file_path must be inside the server's upload directory")
	}
	return real, nil
}

func spool(r io.Reader) (string, error) {
	f, err := os.CreateTemp("", "plaud-*")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(r, maxUpload+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxUpload {
		err = errors.New("the file is larger than 2 GiB")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// publicOnly refuses connections into private networks, so a link cannot make
// the server read its neighbours.
func publicOnly(_, addr string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	_, shared, _ := net.ParseCIDR("100.64.0.0/10")
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || shared.Contains(ip) {
		return errors.New("file_url points into a private network")
	}
	return nil
}

var fetchClient = &http.Client{
	Timeout:   30 * time.Minute,
	Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 20 * time.Second, Control: publicOnly}).DialContext},
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || len(via) > 5 {
			return errors.New("the link redirects to a place that is not allowed")
		}
		return nil
	},
}

func fetch(ctx context.Context, raw string) (file, name string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", "", errors.New("file_url must be an https link")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", "", errors.New("file_url must be an https link")
	}
	resp, err := fetchClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("the file was not downloaded: %w", scrub(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("the file was not downloaded: HTTP %d", resp.StatusCode)
	}
	name = path.Base(u.Path)
	if n := attachmentName(resp.Header.Get("Content-Disposition")); n != "" {
		name = n
	}
	file, err = spool(resp.Body)
	return file, name, scrub(err)
}

// toMP3 converts audio Plaud's import refuses.
func (f *source) toMP3(ctx context.Context) error {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("Plaud does not take .%s files and ffmpeg is not installed to convert it; send mp3, ogg or opus", f.ext)
	}
	out, err := os.CreateTemp("", "plaud-*.mp3")
	if err != nil {
		return err
	}
	out.Close()
	var errs bytes.Buffer
	// Only the file protocol: a playlist must not make ffmpeg open links.
	cmd := exec.CommandContext(ctx, bin, "-nostdin", "-v", "error", "-y", "-protocol_whitelist", "file", "-i", "file:"+f.path,
		"-map", "0:a:0", "-vn", "-codec:a", "libmp3lame", "-q:a", "4", "file:"+out.Name())
	cmd.Stderr = &errs
	if err := cmd.Run(); err != nil {
		os.Remove(out.Name())
		return fmt.Errorf("the audio could not be converted: %s", lastLine(errs.String()))
	}
	f.close()
	f.path, f.temp, f.ext = out.Name(), true, "mp3"
	f.name = strings.TrimSuffix(f.name, filepath.Ext(f.name)) + ".mp3"
	return f.stat()
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}

// send puts the file into Plaud's storage and returns the upload id that a
// confirm call then turns into a recording.
func (s *Server) send(ctx context.Context, f *source, name, kind string) (string, error) {
	var up struct {
		ID   string   `json:"upload_id"`
		URLs []string `json:"part_urls"`
	}
	if err := s.c.post(ctx, v4+"/upload/create", obj{"file_name": name, "file_size": f.size, "file_type": kind, "file_extension": f.ext}, &up); err != nil {
		return "", err
	}
	if want := int((f.size + partSize - 1) / partSize); len(up.URLs) != want {
		return "", fmt.Errorf("Plaud gave %d upload links for %d parts", len(up.URLs), want)
	}
	file, err := os.Open(f.path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var parts []obj
	for i, link := range up.URLs {
		off := int64(i) * partSize
		etag, err := s.putPart(ctx, link, io.NewSectionReader(file, off, min(partSize, f.size-off)))
		if err != nil {
			return "", fmt.Errorf("part %d of %d was not uploaded: %w", i+1, len(up.URLs), err)
		}
		parts = append(parts, obj{"part_number": i + 1, "etag": etag})
	}
	return up.ID, s.c.post(ctx, v4+"/upload/merge-part", obj{"upload_id": up.ID, "parts": parts}, nil)
}

// putPart retries, since sending the same part twice changes nothing.
func (s *Server) putPart(ctx context.Context, link string, r *io.SectionReader) (string, error) {
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(s.c.backoff << attempt):
			}
		}
		r.Seek(0, io.SeekStart)
		var req *http.Request
		if req, err = http.NewRequestWithContext(ctx, http.MethodPut, link, io.NopCloser(r)); err != nil {
			return "", errors.New("Plaud returned a bad upload link")
		}
		req.ContentLength = r.Size()
		var resp *http.Response
		if resp, err = s.c.http.Do(req); err != nil {
			err = scrub(err)
			continue
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			if tag := strings.Trim(resp.Header.Get("ETag"), `"`); tag != "" {
				return tag, nil
			}
			return "", errors.New("storage returned no ETag")
		}
		err = fmt.Errorf("storage answered HTTP %d", resp.StatusCode)
	}
	return "", err
}

func (s *Server) upload(ctx context.Context, in uploadIn) (any, error) {
	start := time.Now()
	if in.Recorded != "" {
		t, err := time.Parse(time.RFC3339, in.Recorded)
		if err != nil {
			return nil, errors.New("recorded_at must look like 2026-01-31T14:00:00+01:00")
		}
		start = t
	}
	f, err := s.open(ctx, in.sourceIn)
	if err != nil {
		return nil, err
	}
	defer f.close()
	if transcoded[f.ext] {
		if err := f.toMP3(ctx); err != nil {
			return nil, err
		}
	}
	kind := importTypes[f.ext]
	if kind == "" {
		return nil, fmt.Errorf("Plaud cannot import %q files; give audio, pdf, txt or md, and set file_name if the extension is missing", f.ext)
	}
	title := or(in.Title, strings.TrimSuffix(f.name, filepath.Ext(f.name)))
	id, err := s.send(ctx, f, title, kind)
	if err != nil {
		return nil, err
	}
	body := obj{"file_id": "f_" + uuidv7(start), "upload_id": id, "file_name": title, "start_time": start.UnixMilli()}
	confirm := "/upload/confirm-file-web"
	if strings.HasPrefix(kind, "audio/") {
		confirm = "/upload/confirm-audio-web"
		body["scene_source"] = sceneWebImport
	}
	return s.confirm(ctx, confirm, body, title)
}

func (s *Server) confirm(ctx context.Context, path string, body obj, title string) (any, error) {
	var d struct {
		FileID string `json:"file_id"`
	}
	if err := s.c.post(ctx, v4+path, body, &d); err != nil {
		var ae *apiError
		if !errors.As(err, &ae) {
			return nil, fmt.Errorf("the connection broke while finishing the upload, look for %q in Plaud before trying again: %w", title, err)
		}
		return nil, err
	}
	return obj{"recording_id": or(d.FileID, body["file_id"].(string)), "name": title}, nil
}

func (s *Server) attach(ctx context.Context, in attachIn) (any, error) {
	d, err := s.c.detail(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	w := d.wrapper()
	if w == "" {
		return nil, errors.New("this recording has no folder of its own, so Plaud has no place for attachments")
	}
	f, err := s.open(ctx, in.sourceIn)
	if err != nil {
		return nil, err
	}
	defer f.close()
	kind := attachTypes[f.ext]
	if kind == "" {
		return nil, fmt.Errorf("Plaud cannot attach %q files", f.ext)
	}
	limit := int64(15 << 20)
	switch {
	case strings.HasPrefix(kind, "text/"):
		limit = 2 << 20
	case strings.HasPrefix(kind, "image/"):
		limit = 20 << 20
	}
	if f.size > limit {
		return nil, fmt.Errorf("the file is too large: Plaud takes up to %d MiB of this kind", limit>>20)
	}
	id, err := s.send(ctx, f, f.name, kind)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return s.confirm(ctx, "/upload/confirm-file-web", obj{"file_id": "f_" + uuidv7(now), "upload_id": id, "file_name": f.name,
		"start_time": now.UnixMilli(), "target_node_id": w}, f.name)
}

func attachmentName(disposition string) string {
	_, params, err := mime.ParseMediaType(disposition)
	if err != nil || params["filename"] == "" {
		return ""
	}
	return path.Base(params["filename"])
}
