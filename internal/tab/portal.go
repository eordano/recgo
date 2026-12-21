package tab

// The portal bridge: recgo-tab dialing OUT to a portal server's
// ?intent=bridge lane and serving read-only file tools over the output
// root, so an agent anywhere portal is reachable reads the live session --
// no inbound port on this machine, no sync, no copies. This is deliberate
// egress and is treated like the remote STT backend: off by default, the
// destination announced on stderr before anything is served, and pinned by
// noupstream_test. What it exposes is bounded in three ways: the tool set
// is read-only by construction (write:false in the hello, and the server
// filters the advertisement against the same rule), every path is confined
// to the output root with symlinks resolved, and read_bytes refuses files
// over its cap rather than truncating them.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	portalMaxRead    = 256 << 10
	portalMaxBytes   = 4 << 20
	portalMaxList    = 500
	portalBackoffMax = 15 * time.Second
)

var portalMime = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".wav": "audio/wav",
}

type portalTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

func pathSchema(required bool) map[string]any {
	req := []string{}
	if required {
		req = []string{"path"}
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
		"required": req,
	}
}

func portalTools() []portalTool {
	return []portalTool{
		{"list_dir", "List one directory of the recording output root, not recursively. " +
			"Entries are sorted, directories marked with a trailing slash. " +
			"Paths are relative to the root; omit for the root itself.", pathSchema(false)},
		{"read_file", "Read a text file under the recording output root (up to 256KB, " +
			"longer files come back truncated with their real size). " +
			"SESSION.live.md in the newest folder is the live session document.", pathSchema(true)},
		{"read_bytes", "Read a file under the recording output root as raw bytes, for " +
			"screenshots and audio. Returns JSON {\"b64\", \"mime\", \"size\"} with the whole " +
			"file base64-encoded; files over 4MB are refused with their size rather than " +
			"truncated.", pathSchema(true)},
	}
}

// PortalURL turns a server base URL (ws://, wss://, http://, https://, or
// bare host) and a room name into the bridge lane URL.
func PortalURL(server, room string) string {
	server = strings.TrimSuffix(server, "/")
	for _, s := range [][2]string{{"https://", "wss://"}, {"http://", "ws://"}} {
		if strings.HasPrefix(server, s[0]) {
			server = s[1] + server[len(s[0]):]
		}
	}
	if !strings.HasPrefix(server, "ws://") && !strings.HasPrefix(server, "wss://") {
		server = "ws://" + server
	}
	return server + "/?intent=bridge&room=" + url.QueryEscape(room)
}

type PortalBridge struct {
	url    string
	root   string
	logf   func(string, ...any)
	cancel context.CancelFunc
	done   chan struct{}
}

// StartPortalBridge resolves root, announces what is about to be exposed,
// and keeps one bridge connection alive with backoff until Close. The
// caller has already opted in; the announcement is so the terminal states
// the destination before the first byte can leave.
func StartPortalBridge(server, room, root string, logf func(string, ...any)) (*PortalBridge, error) {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("portal: resolve root: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &PortalBridge{
		url:    PortalURL(server, room),
		root:   real,
		logf:   logf,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	b.logf("portal: exposing %s READ-ONLY to room %q at %s -- anyone in that room can read the session as it records", real, room, server)
	go b.run(ctx)
	return b, nil
}

func (b *PortalBridge) Close() {
	b.cancel()
	<-b.done
}

func (b *PortalBridge) run(ctx context.Context) {
	defer close(b.done)
	delay := time.Second
	for ctx.Err() == nil {
		if err := b.serve(ctx); err != nil && ctx.Err() == nil {
			b.logf("portal: %v (retrying in %s)", err, delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay *= 2; delay > portalBackoffMax {
			delay = portalBackoffMax
		}
	}
}

func (b *PortalBridge) serve(ctx context.Context) error {
	dctx, dcancel := context.WithTimeout(ctx, 45*time.Second)
	conn, _, err := websocket.Dial(dctx, b.url, nil)
	dcancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(-1)

	if err := wsjson.Write(ctx, conn, map[string]any{
		"t": "hello", "root": b.root, "write": false,
		"caps": []string{"fs"}, "tools": portalTools(),
	}); err != nil {
		return err
	}
	b.logf("portal: bridge connected")

	for {
		var msg struct {
			T     string          `json:"t"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			return fmt.Errorf("bridge read: %w", err)
		}
		if msg.T != "tool_call" {
			continue
		}
		content, err := b.call(msg.Name, msg.Input)
		reply := map[string]any{"t": "tool_result", "id": msg.ID, "content": content}
		if err != nil {
			reply["content"] = err.Error()
			reply["is_error"] = true
		}
		if err := wsjson.Write(ctx, conn, reply); err != nil {
			return err
		}
	}
}

func (b *PortalBridge) call(name string, input json.RawMessage) (string, error) {
	var in struct {
		Path string `json:"path"`
	}
	if len(input) > 0 {
		if err := json.Unmarshal(input, &in); err != nil {
			return "", fmt.Errorf("bad input: %w", err)
		}
	}
	switch name {
	case "list_dir":
		return b.listDir(in.Path)
	case "read_file":
		return b.readFile(in.Path)
	case "read_bytes":
		return b.readBytes(in.Path)
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// confine resolves a tool path under the root: textual escapes are removed
// by rooting the cleaned path, then symlinks on the deepest existing
// ancestor are resolved so a link inside the tree cannot point out of it.
func (b *PortalBridge) confine(p string) (string, error) {
	abs := filepath.Join(b.root, filepath.Clean("/"+p))
	probe := abs
	for {
		if _, err := os.Lstat(probe); err == nil || probe == b.root {
			break
		}
		probe = filepath.Dir(probe)
	}
	real, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return "", err
	}
	real += abs[len(probe):]
	if real != b.root && !strings.HasPrefix(real, b.root+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes the output root: %s", p)
	}
	return real, nil
}

func (b *PortalBridge) listDir(p string) (string, error) {
	dir, err := b.confine(p)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) > portalMaxList {
		names = names[:portalMaxList]
	}
	if len(names) == 0 {
		return "(empty)", nil
	}
	return strings.Join(names, "\n"), nil
}

func (b *PortalBridge) readFile(p string) (string, error) {
	file, err := b.confine(p)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", err
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, portalMaxRead)
	n, _ := f.Read(buf)
	text := string(buf[:n])
	if info.Size() > portalMaxRead {
		text += fmt.Sprintf("\n...(truncated, %d bytes total)", info.Size())
	}
	return text, nil
}

func (b *PortalBridge) readBytes(p string) (string, error) {
	file, err := b.confine(p)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", err
	}
	if info.Size() > portalMaxBytes {
		return "", fmt.Errorf("%s is %d bytes; the binary read cap is %d", p, info.Size(), portalMaxBytes)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	mime := portalMime[strings.ToLower(filepath.Ext(file))]
	if mime == "" {
		mime = "application/octet-stream"
	}
	doc, err := json.Marshal(map[string]any{
		"b64": base64.StdEncoding.EncodeToString(raw), "mime": mime, "size": len(raw),
	})
	return string(doc), err
}

// InteractivePortalURL builds the ?intent=interactive WebSocket URL for a capture peer.
func InteractivePortalURL(server, room, role, peer, token string) string {
	server = strings.TrimSuffix(strings.TrimSpace(server), "/")
	for _, s := range [][2]string{{"https://", "wss://"}, {"http://", "ws://"}} {
		if strings.HasPrefix(server, s[0]) {
			server = s[1] + server[len(s[0]):]
		}
	}
	if !strings.HasPrefix(server, "ws://") && !strings.HasPrefix(server, "wss://") {
		server = "ws://" + server
	}
	q := url.Values{}
	q.Set("intent", "interactive")
	q.Set("room", room)
	if role == "" {
		role = "capture"
	}
	q.Set("role", role)
	if peer != "" {
		q.Set("peer", peer)
	}
	if token != "" {
		q.Set("token", token)
	}
	return server + "/?" + q.Encode()
}

// PackInteractiveBinary encodes [u16be header_len][utf8 JSON header][payload]
// matching Portal's ?intent=interactive binary frame contract.
func PackInteractiveBinary(header map[string]any, payload []byte) ([]byte, error) {
	hb, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	if len(hb) > 65535 {
		return nil, fmt.Errorf("binary header too large: %d", len(hb))
	}
	out := make([]byte, 2+len(hb)+len(payload))
	binary.BigEndian.PutUint16(out[:2], uint16(len(hb)))
	copy(out[2:2+len(hb)], hb)
	copy(out[2+len(hb):], payload)
	return out, nil
}

// UnpackInteractiveBinary decodes a Portal ?intent=interactive binary frame.
func UnpackInteractiveBinary(frame []byte) (map[string]any, []byte, error) {
	if len(frame) < 2 {
		return nil, nil, fmt.Errorf("binary frame too short")
	}
	hlen := int(binary.BigEndian.Uint16(frame[:2]))
	if 2+hlen > len(frame) {
		return nil, nil, fmt.Errorf("binary header truncated")
	}
	var hdr map[string]any
	if err := json.Unmarshal(frame[2:2+hlen], &hdr); err != nil {
		return nil, nil, err
	}
	return hdr, frame[2+hlen:], nil
}

type outboundFrame struct {
	typ       websocket.MessageType
	data      []byte
	ephemeral bool
}

type AudioLevel struct {
	RMS  float32 `json:"rms"`
	Peak float32 `json:"peak"`
}

type InteractivePortal struct {
	url   string
	room  string
	peer  string
	logf  func(string, ...any)
	onCmd func(action string, d map[string]any)

	cancel context.CancelFunc
	done   chan struct{}
	sendCh chan outboundFrame

	mu          sync.Mutex
	streams     []StreamInfo
	sessionMeta map[string]any
	link        *InteractiveLink
}

type InteractivePortalOptions struct {
	Server string
	Room   string
	Peer   string
	Token  string
	Logf   func(string, ...any)
	OnCmd  func(action string, d map[string]any)
}

func StartInteractivePortal(o InteractivePortalOptions) (*InteractivePortal, error) {
	if strings.TrimSpace(o.Server) == "" {
		return nil, fmt.Errorf("interactive portal: server URL required")
	}
	if strings.TrimSpace(o.Room) == "" {
		return nil, fmt.Errorf("interactive portal: room name required")
	}
	logf := o.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	peer := o.Peer
	if peer == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "local"
		}
		peer = fmt.Sprintf("recgo-%s-%d", host, os.Getpid())
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &InteractivePortal{
		url:    InteractivePortalURL(o.Server, o.Room, "capture", peer, o.Token),
		room:   o.Room,
		peer:   peer,
		logf:   logf,
		onCmd:  o.OnCmd,
		cancel: cancel,
		done:   make(chan struct{}),
		sendCh: make(chan outboundFrame, 128),
		link:   &InteractiveLink{PortalRoom: o.Room},
	}
	logf("portal-interactive: streaming capture events to room %q at %s (peer %s)", o.Room, o.Server, peer)
	go p.run(ctx)
	return p, nil
}

func (p *InteractivePortal) Close() {
	if p == nil {
		return
	}
	p.cancel()
	<-p.done
}

func (p *InteractivePortal) Room() string {
	if p == nil {
		return ""
	}
	return p.room
}

func (p *InteractivePortal) InteractiveLink() *InteractiveLink {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.link == nil {
		return nil
	}
	cp := *p.link
	return &cp
}

func (p *InteractivePortal) enqueue(f outboundFrame) {
	if p == nil {
		return
	}
	select {
	case p.sendCh <- f:
	default:
		if f.ephemeral {
			return
		}
		select {
		case <-p.sendCh:
		default:
		}
		select {
		case p.sendCh <- f:
		default:
		}
	}
}

func (p *InteractivePortal) PublishJSON(mtype string, to []string, d map[string]any, ephemeral bool) {
	if p == nil {
		return
	}
	env := map[string]any{
		"v":  1,
		"t":  mtype,
		"ts": time.Now().UnixMilli(),
		"d":  d,
	}
	if len(to) > 0 {
		env["to"] = to
	}
	b, err := json.Marshal(env)
	if err != nil {
		return
	}
	p.enqueue(outboundFrame{typ: websocket.MessageText, data: b, ephemeral: ephemeral})
}

func (p *InteractivePortal) PublishStreams(streams []StreamInfo) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.streams = append([]StreamInfo(nil), streams...)
	p.mu.Unlock()
	p.PublishJSON("audio.streams", nil, map[string]any{"streams": streams}, false)
}

func (p *InteractivePortal) PublishLevels(levels map[string]AudioLevel) {
	if p == nil || len(levels) == 0 {
		return
	}
	p.PublishJSON("audio.levels", []string{"ui"}, map[string]any{"levels": levels}, true)
}

func (p *InteractivePortal) PublishSTTPartial(streamID, role, itemID, text string) {
	if p == nil || strings.TrimSpace(text) == "" {
		return
	}
	p.PublishJSON("stt.partial", []string{"agent", "ui"}, map[string]any{
		"stream_id": streamID, "role": role, "item_id": itemID, "text": text,
	}, true)
}

func (p *InteractivePortal) PublishSTTFinal(streamID, role string, triggersAgent bool, itemID, text string, sessionMs float64) {
	if p == nil || strings.TrimSpace(text) == "" {
		return
	}
	p.PublishJSON("stt.final", []string{"agent", "ui"}, map[string]any{
		"stream_id":      streamID,
		"role":           role,
		"triggers_agent": triggersAgent,
		"item_id":        itemID,
		"text":           text,
		"session_ms":     sessionMs,
	}, false)
}

func (p *InteractivePortal) PublishSessionMeta(meta map[string]any) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.sessionMeta = meta
	p.mu.Unlock()
	p.PublishJSON("session.meta", nil, meta, false)
}

func (p *InteractivePortal) PublishFrame(frameID string, jpegBytes []byte, meta map[string]any) {
	if p == nil || len(jpegBytes) == 0 {
		return
	}
	hdr := map[string]any{
		"v":    1,
		"t":    "frame",
		"id":   frameID,
		"mime": "image/jpeg",
		"to":   []string{"agent", "ui"},
	}
	for k, v := range meta {
		hdr[k] = v
	}
	pkt, err := PackInteractiveBinary(hdr, jpegBytes)
	if err != nil {
		return
	}
	p.enqueue(outboundFrame{typ: websocket.MessageBinary, data: pkt, ephemeral: true})
}

func (p *InteractivePortal) PublishImageFile(frameID, path string, meta map[string]any) {
	if p == nil || path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 72}); err != nil {
		return
	}
	b := img.Bounds()
	m := map[string]any{"w": b.Dx(), "h": b.Dy(), "file": filepath.Base(path)}
	for k, v := range meta {
		m[k] = v
	}
	p.PublishFrame(frameID, buf.Bytes(), m)
}

func (p *InteractivePortal) PublishTabEvent(outDir string, e Event) {
	if p == nil {
		return
	}
	frameID := ""
	shotFile := e.FullShot
	if shotFile == "" {
		for _, s := range e.Shots {
			if s.Captured && s.File != "" {
				shotFile = s.File
				if s.Label == "at" {
					break
				}
			}
		}
	}
	if shotFile != "" && outDir != "" {
		frameID = fmt.Sprintf("f-%s-%d", e.Kind, e.Seq)
		shotMeta := map[string]any{"session_ms": e.T, "kind": e.Kind}
		if e.Kind == "click" {
			shotMeta["click"] = []float64{e.X, e.Y}
		}
		go p.PublishImageFile(frameID, filepath.Join(outDir, shotFile), shotMeta)
	}

	d := map[string]any{
		"session_ms": e.T,
		"seq":        e.Seq,
	}
	if frameID != "" {
		d["frame_id"] = frameID
	}
	if e.Title != "" {
		d["window"] = e.Title
	}
	if e.URL != "" {
		d["url"] = e.URL
	}
	if e.Text != "" {
		d["text"] = e.Text
	}
	if e.Note != "" {
		d["note"] = e.Note
	}
	if e.Elem != nil {
		d["selector"] = e.Elem.Selector
		if e.Elem.Text != "" {
			d["elem_text"] = e.Elem.Text
		}
	}

	switch e.Kind {
	case "click":
		d["x"] = e.X
		d["y"] = e.Y
		d["line"] = clickLine(e)
		p.PublishJSON("input.click", []string{"agent", "ui"}, d, false)
	case "mark":
		p.PublishJSON("input.mark", []string{"agent", "ui"}, d, false)
	case "focus", "window-appear":
		d["kind"] = e.Kind
		p.PublishJSON("input.focus", []string{"agent", "ui"}, d, false)
	case "typing":
		d["line"] = typingLine(e)
		p.PublishJSON("input.typing", []string{"agent", "ui"}, d, false)
	case "navigation", "tab-switch":
		p.PublishJSON("input.navigate", []string{"agent", "ui"}, d, false)
	case "note":
		p.PublishJSON("input.note", []string{"agent", "ui"}, d, false)
	default:
		if isError(e) {
			d["line"] = errorLine(e)
			p.PublishJSON("input.error", []string{"agent", "ui"}, d, false)
		}
	}
}

func (p *InteractivePortal) run(ctx context.Context) {
	defer close(p.done)
	delay := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := p.serve(ctx)
		if err != nil && ctx.Err() == nil {
			p.logf("portal-interactive: %v (retrying in %s)", err, delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay *= 2; delay > portalBackoffMax {
			delay = portalBackoffMax
		}
	}
}

func (p *InteractivePortal) serve(ctx context.Context) error {
	dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dctx, p.url, nil)
	dcancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(8 << 20)

	p.mu.Lock()
	streams := append([]StreamInfo(nil), p.streams...)
	meta := p.sessionMeta
	p.mu.Unlock()
	if len(streams) > 0 {
		p.PublishStreams(streams)
	}
	if meta != nil {
		p.PublishSessionMeta(meta)
	}

	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	errCh := make(chan error, 2)

	go func() {
		for {
			select {
			case <-sctx.Done():
				errCh <- nil
				return
			case f := <-p.sendCh:
				wctx, wcancel := context.WithTimeout(sctx, 5*time.Second)
				err := conn.Write(wctx, f.typ, f.data)
				wcancel()
				if err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	go func() {
		for {
			typ, data, err := conn.Read(sctx)
			if err != nil {
				errCh <- err
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var msg struct {
				T string         `json:"t"`
				D map[string]any `json:"d"`
			}
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			p.handleInbound(msg.T, msg.D)
		}
	}()

	err = <-errCh
	scancel()
	return err
}

func (p *InteractivePortal) handleInbound(mtype string, d map[string]any) {
	switch mtype {
	case "agent.status":
		p.updateLink(d)
	case "room.state":
		if st, ok := d["agent_status"].(map[string]any); ok {
			p.updateLink(st)
		}
	case "cmd":
		action, _ := d["action"].(string)
		if action != "" && p.onCmd != nil {
			p.onCmd(action, d)
		}
	}
}

func (p *InteractivePortal) updateLink(st map[string]any) {
	if st == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.link == nil {
		p.link = &InteractiveLink{PortalRoom: p.room}
	}
	if s, ok := st["interactive_session_id"].(string); ok && s != "" {
		p.link.SessionID = s
	}
	if s, ok := st["host"].(string); ok && s != "" {
		p.link.AgentHost = s
	}
	if s, ok := st["repo"].(string); ok && s != "" {
		p.link.Repo = s
	}
	if s, ok := st["adapter"].(string); ok && s != "" {
		p.link.Adapter = s
	}
	if s, ok := st["trajectory_ref"].(string); ok && s != "" {
		p.link.TrajectoryRef = s
	}
}
