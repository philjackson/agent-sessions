package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SessionState describes what a live session is doing, as reported by the
// Claude Code process itself via ~/.claude/sessions/<pid>.json.
type SessionState string

const (
	StateRunning SessionState = "running" // Claude's turn is in progress
	StateWaiting SessionState = "waiting" // blocked on the user, e.g. a permission prompt
	StateIdle    SessionState = "idle"    // waiting for the next prompt
	StateUnknown SessionState = "unknown" // the registry reported a status we don't know
)

// sessionStates is the canonical display order for live-state summaries.
var sessionStates = []SessionState{StateRunning, StateWaiting, StateIdle}

// registryStates translates the registry's status vocabulary to ours.
var registryStates = map[string]SessionState{
	"busy":    StateRunning,
	"waiting": StateWaiting,
	"idle":    StateIdle,
}

// Session is one Claude Code session transcript found on this machine.
type Session struct {
	Archived bool // stored in the searchable archive
	ID       string
	File     string
	CWD      string
	Branch   string
	Slug     string
	Title    string
	LastMsg  string    // most recent assistant text, collapsed to one line
	Modified time.Time // transcript file mtime
	Activity time.Time // timestamp of the last real entry; drives sort order
	Size     int64
	State    SessionState // empty unless Live
	PID      int          // the running claude process; 0 unless Live
	Pane     string       // session:window.pane hosting the process, if any
	Worktree bool         // true if CWD is a git worktree (not the main repo)
}

// When is the time shown for the session: its last real activity, falling
// back to the file mtime for stubs that have no timestamped entries.
func (s Session) When() time.Time {
	if s.Activity.IsZero() {
		return s.Modified
	}
	return s.Activity
}

// Live reports whether a running claude process is attached to the session.
func (s Session) Live() bool {
	return s.PID != 0
}

// InTmux reports whether the session's process sits in a tmux pane, i.e. the
// default Enter command can jump to it without attaching a new terminal.
func (s Session) InTmux() bool {
	return s.Pane != ""
}

// Project returns a short display name for the session's working directory.
func (s Session) Project() string {
	if s.CWD == "" {
		return "?"
	}
	return displayPath(s.CWD)
}

// ShortProject is Project with every directory between the first and the
// last cut to its first letter, so the most telling parts survive a narrow
// column.
func (s Session) ShortProject() string {
	return abbreviatePath(s.Project())
}

// abbreviatePath cuts each path component except the first and last to its
// first rune (keeping a leading dot), e.g. ~/Projects/One/Two ->
// ~/Projects/O/Two.
func abbreviatePath(path string) string {
	parts := strings.Split(path, "/")
	first := true
	for i, p := range parts[:len(parts)-1] {
		if p == "~" || p == "" {
			continue
		}
		if first {
			first = false
			continue
		}
		n := 1
		if p[0] == '.' && len(p) > 1 {
			n = 2
		}
		parts[i] = string([]rune(p)[:n])
	}
	return strings.Join(parts, "/")
}

// displayPath shortens a path under the user's home directory to ~.
func displayPath(path string) string {
	if home, _ := os.UserHomeDir(); home != "" {
		if rest, ok := strings.CutPrefix(path, home); ok {
			return "~" + rest
		}
	}
	return path
}

// Delete removes the session's transcript and its sidecar directory
// (subagent transcripts, tool results).
func (s Session) Delete() error {
	if err := os.Remove(s.File); err != nil {
		return err
	}
	if s.Archived {
		return os.RemoveAll(filepath.Dir(s.File))
	}
	return os.RemoveAll(strings.TrimSuffix(s.File, ".jsonl"))
}

// matches reports whether the lowercase query appears in any of the
// session's searchable fields, falling back to the transcript's full text
// (ld may be nil, skipping the content search).
func (s Session) matches(q string, ld *loader) bool {
	for _, f := range []string{s.Subject(), s.Project(), s.Branch, s.ID, s.CWD, s.Pane} {
		if strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	return ld != nil && strings.Contains(ld.content(s), q)
}

// Subject is the line shown in the index: custom title, else AI title, else
// first prompt, else slug.
func (s Session) Subject() string {
	if s.Title != "" {
		return s.Title
	}
	if s.Slug != "" {
		return "(" + s.Slug + ")"
	}
	return "(empty session)"
}

// transcriptLine covers the JSONL fields we care about across entry types.
type transcriptLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	AITitle   string `json:"aiTitle"`
	// CustomTitle is set by /rename and by Claude Desktop, which names its
	// sessions this way instead of writing an aiTitle.
	CustomTitle string `json:"customTitle"`
	CWD         string `json:"cwd"`
	GitBranch   string `json:"gitBranch"`
	Slug        string `json:"slug"`
	IsMeta      bool   `json:"isMeta"`
	Message     *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

const (
	headScanBytes = 256 * 1024
	tailScanBytes = 64 * 1024
)

// currentBranch reads the branch a working directory is on straight from
// .git/HEAD, without spawning git. Returns "" when cwd isn't a git repo
// (or no longer exists) and "HEAD" when detached.
func currentBranch(cwd string) string {
	gitPath := filepath.Join(cwd, ".git")
	fi, err := os.Stat(gitPath)
	if err != nil {
		return ""
	}
	dir := gitPath
	if !fi.IsDir() { // a worktree: .git is a file pointing at the real dir
		data, err := os.ReadFile(gitPath)
		if err != nil {
			return ""
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
		rest, ok := strings.CutPrefix(line, "gitdir: ")
		if !ok {
			return ""
		}
		if !filepath.IsAbs(rest) {
			rest = filepath.Join(cwd, rest)
		}
		dir = rest
	}
	data, err := os.ReadFile(filepath.Join(dir, "HEAD"))
	if err != nil {
		return ""
	}
	if ref, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: refs/heads/"); ok {
		return ref
	}
	return "HEAD" // detached
}

// isWorktree reports whether cwd is a git worktree (not the main repository).
func isWorktree(cwd string) bool {
	if cwd == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(cwd, ".git"))
	if err != nil {
		return false
	}
	return !fi.IsDir()
}

// claudeDir returns the path of a directory under ~/.claude.
func claudeDir(elem ...string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{home, ".claude"}, elem...)...), nil
}

// loader loads sessions, caching parsed transcript metadata and full text
// between calls so the periodic refresh only re-parses files that actually
// changed and the search filter never rereads an unchanged transcript.
type loader struct {
	cache map[string]Session // by path; entries hold no live state

	// The content cache is shared by the search filter (UI goroutine) and
	// background warming, so it has its own lock.
	mu           sync.Mutex
	texts        map[string]cachedContent // by path; lowercased conversation text
	contentBytes int                      // total size of the content cache
	warming      atomic.Bool              // a warm pass is in progress
}

func newLoader() *loader {
	return &loader{
		cache: map[string]Session{},
		texts: map[string]cachedContent{},
	}
}

// Load scans ~/.claude/projects for session transcripts, newest first, with
// live processes marked. Not safe for concurrent calls.
func (ld *loader) Load() ([]Session, error) {
	root, err := claudeDir("projects")
	if err != nil {
		return nil, err
	}
	projectDirs, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	var sessions []Session
	fresh := make(map[string]Session, len(ld.cache))
	branches := map[string]string{} // live branch per cwd, this pass
	for _, pd := range projectDirs {
		if !pd.IsDir() {
			continue
		}
		dir := filepath.Join(root, pd.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			path := filepath.Join(dir, f.Name())
			s, ok := ld.cache[path]
			if !ok || !s.Modified.Equal(info.ModTime()) || s.Size != info.Size() {
				s = Session{
					ID:       strings.TrimSuffix(f.Name(), ".jsonl"),
					File:     path,
					Modified: info.ModTime(),
					Size:     info.Size(),
				}
				parseTranscript(&s)
			}
			fresh[path] = s
			// The transcript's branch is only as fresh as the session's
			// last activity; prefer what the directory is on right now.
			if s.CWD != "" {
				b, ok := branches[s.CWD]
				if !ok {
					b = currentBranch(s.CWD)
					branches[s.CWD] = b
				}
				if b != "" {
					s.Branch = b
				}
			}
			s.Worktree = isWorktree(s.CWD)
			sessions = append(sessions, s)
		}
	}
	ld.cache = fresh // also drops entries for deleted files

	// Float live sessions (a running claude process) to the top, then order by
	// last real activity, newest first. Sessions with no timestamped entries
	// (e.g. mode-only stubs) have a zero Activity and sink to the bottom; mtime
	// only breaks ties among them. markLive runs first so Live() is set while
	// sorting.
	markLive(sessions)
	archived, err := loadArchive()
	if err != nil {
		return nil, err
	}
	sessions = append(sessions, archived...)
	sort.Slice(sessions, func(i, j int) bool {
		if la, lb := sessions[i].Live(), sessions[j].Live(); la != lb {
			return la
		}
		a, b := sessions[i].Activity, sessions[j].Activity
		if !a.Equal(b) {
			return a.After(b)
		}
		return sessions[i].Modified.After(sessions[j].Modified)
	})
	return sessions, nil
}

// content returns the transcript's lowercased conversation text for
// content search, caching it by path and revalidating against size and mtime so a
// file that changed since the last refresh is reread. Files past the cache
// limit are read on every call.
// ponytail: fixed cap, stale entries of deleted files linger until evicted;
// LRU if transcript collections grow past it.
const contentCacheLimit = 256 << 20

type cachedContent struct {
	text    string
	modTime time.Time
	size    int64
}

func (ld *loader) content(s Session) string {
	ld.mu.Lock()
	e, ok := ld.texts[s.File]
	ld.mu.Unlock()
	if ok && e.size == s.Size && e.modTime.Equal(s.Modified) {
		return e.text
	}
	f, err := os.Open(s.File)
	if err != nil {
		return ""
	}
	text := conversationText(f)
	f.Close()
	e = cachedContent{modTime: s.Modified, size: s.Size, text: text}
	ld.mu.Lock()
	defer ld.mu.Unlock()
	if old, ok := ld.texts[s.File]; ok {
		ld.contentBytes -= len(old.text)
		delete(ld.texts, s.File)
	}
	if ld.contentBytes+len(e.text) <= contentCacheLimit {
		ld.texts[s.File] = e
		ld.contentBytes += len(e.text)
	}
	return e.text
}

// warmContent fills the content cache for sessions so the first search
// doesn't stall on parsing every transcript. Unchanged files are a cheap
// cache hit; overlapping calls return immediately.
func (ld *loader) warmContent(sessions []Session) {
	if !ld.warming.CompareAndSwap(false, true) {
		return
	}
	defer ld.warming.Store(false)
	for _, s := range sessions {
		ld.content(s)
	}
}

// conversationText returns the lowercased text of the user and assistant
// messages in a transcript. Attachments, tool listings, tool results and
// injected system reminders are left out: they repeat across every session
// (every transcript lists the same MCP tools), so searching them matches
// everything and narrows nothing.
func conversationText(r io.Reader) string {
	var b strings.Builder
	scan(r, func(l transcriptLine) {
		if (l.Type != "user" && l.Type != "assistant") || l.IsMeta || l.Message == nil {
			return
		}
		for _, text := range contentTexts(l.Message.Content) {
			text = stripSystemReminders(text)
			if strings.TrimSpace(text) == "" {
				continue
			}
			b.WriteString(strings.ToLower(text))
			b.WriteByte('\n')
		}
	})
	return b.String()
}

// stripSystemReminders removes <system-reminder>…</system-reminder> spans.
func stripSystemReminders(text string) string {
	const open, close = "<system-reminder>", "</system-reminder>"
	for {
		i := strings.Index(text, open)
		if i < 0 {
			return text
		}
		j := strings.Index(text[i:], close)
		if j < 0 {
			return text[:i]
		}
		text = text[:i] + text[i+j+len(close):]
	}
}

// parseTranscript fills metadata by scanning the head of the file (for the
// first user prompt and title) and the tail (for the latest branch/cwd).
func parseTranscript(s *Session) {
	f, err := os.Open(s.File)
	if err != nil {
		return
	}
	defer f.Close()

	var firstPrompt, customTitle string
	absorbTitled := func(l transcriptLine) {
		absorb(s, l)
		if l.CustomTitle != "" {
			customTitle = l.CustomTitle
		}
	}
	scan(io.LimitReader(f, headScanBytes), func(l transcriptLine) {
		absorbTitled(l)
		if firstPrompt == "" {
			firstPrompt = userPrompt(l)
		}
	})

	if s.Size > headScanBytes {
		// Rescan the end of the file (overlapping the head scan is harmless:
		// absorb lets later lines win) so lastEv reflects the final entry.
		off := max(s.Size-tailScanBytes, 0)
		if _, err := f.Seek(off, io.SeekStart); err == nil {
			r := bufio.NewReader(f)
			r.ReadString('\n') // drop partial first line
			scan(r, absorbTitled)
		}
	}

	switch {
	case customTitle != "":
		s.Title = customTitle
	case s.Title == "":
		s.Title = firstPrompt
	}
}

// absorb copies metadata fields from a transcript line, later lines winning.
func absorb(s *Session, l transcriptLine) {
	if l.AITitle != "" {
		s.Title = l.AITitle
	}
	if l.CWD != "" {
		s.CWD = l.CWD
	}
	if l.GitBranch != "" {
		s.Branch = l.GitBranch
	}
	if l.Slug != "" {
		s.Slug = l.Slug
	}
	if txt := assistantText(l); txt != "" {
		s.LastMsg = txt
	}
	// Track the newest entry that carries a timestamp. Mode/permission-mode
	// records have none, so they never advance Activity — that keeps sessions
	// ordered by real conversation activity rather than by file mtime, which a
	// stray mode write bumps without anything actually happening.
	if l.Timestamp != "" {
		if t, err := time.Parse(time.RFC3339, l.Timestamp); err == nil && t.After(s.Activity) {
			s.Activity = t
		}
	}
}

// assistantText returns the collapsed text of an assistant message, or "".
// Tool-call preambles and pure tool-use turns yield no text and are skipped,
// so LastMsg tracks the last thing Claude actually said.
func assistantText(l transcriptLine) string {
	if l.Type != "assistant" || l.Message == nil || l.Message.Role != "assistant" {
		return ""
	}
	text := strings.TrimSpace(contentText(l.Message.Content))
	if text == "" {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

// contentText returns the first text found in a message content value.
func contentText(raw json.RawMessage) string {
	if texts := contentTexts(raw); len(texts) > 0 {
		return texts[0]
	}
	return ""
}

// contentTexts returns every text in a message content value, which is
// either a plain string or an array of typed blocks.
func contentTexts(raw json.RawMessage) []string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []string{text}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" {
			texts = append(texts, b.Text)
		}
	}
	return texts
}

// maxLineBytes caps a single transcript line; longer lines are skipped.
const maxLineBytes = 2 * 1024 * 1024

// scan parses JSONL lines from r, ignoring anything malformed or oversized.
// An oversized line (a pasted image, a huge tool result) is discarded without
// buffering it, and scanning carries on with the next line. bufio.Scanner
// can't do this: it stops for good at the first line over its limit.
func scan(r io.Reader, fn func(transcriptLine)) {
	br := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	skipping := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !skipping {
			if len(line)+len(bytes.TrimRight(chunk, "\r\n")) > maxLineBytes {
				skipping, line = true, line[:0]
			} else {
				line = append(line, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue // same line, more to come
		}
		if !skipping && len(line) > 0 {
			var l transcriptLine
			if json.Unmarshal(line, &l) == nil {
				fn(l)
			}
		}
		line, skipping = line[:0], false
		if err != nil {
			return
		}
	}
}

// userPrompt extracts human-typed text from a user line, or "".
func userPrompt(l transcriptLine) string {
	if l.Type != "user" || l.IsMeta || l.Message == nil || l.Message.Role != "user" {
		return ""
	}
	// Skip slash-command wrappers, hook output, and injected reminders, which
	// Claude Desktop puts in a block ahead of the typed prompt.
	for _, text := range contentTexts(l.Message.Content) {
		text = strings.TrimSpace(text)
		if text == "" || strings.HasPrefix(text, "<") {
			continue
		}
		text, _, _ = strings.Cut(text, "\n")
		return text
	}
	return ""
}

// registrySession mirrors ~/.claude/sessions/<pid>.json, the per-process
// status file each running Claude Code instance maintains.
type registrySession struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	StartedAt int64  `json:"startedAt"` // milliseconds since the epoch
	Status    string `json:"status"`
}

// procStartTolerance is how far a process's start time may sit from the
// registry's startedAt stamp and still count as the same process. The CLI
// records startedAt a second or two into its boot; anything further off
// means the pid was recycled by an unrelated process.
const procStartTolerance = 15 * time.Second

// liveInfo is what the registry tells us about one running session.
type liveInfo struct {
	State SessionState
	PID   int
}

// markLive attaches the live state reported by running Claude Code
// processes and locates the tmux pane hosting each live session.
func markLive(sessions []Session) {
	live := liveStates()
	var panes map[int]paneInfo
	loaded := false
	for i := range sessions {
		info, ok := live[sessions[i].ID]
		if !ok {
			continue
		}
		sessions[i].State = info.State
		sessions[i].PID = info.PID
		if !loaded {
			panes, loaded = tmuxPanes(), true
		}
		if p, ok := paneFor(panes, info.PID); ok {
			sessions[i].Pane = p.Name
		}
	}
}

// liveStates reads the session registry and returns sessionID -> liveInfo for
// sessions whose process is still alive. Registry files of crashed sessions
// can linger, so each pid is checked against its process start time.
func liveStates() map[string]liveInfo {
	live := map[string]liveInfo{}
	dir, err := claudeDir("sessions")
	if err != nil {
		return live
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return live
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var r registrySession
		if err := json.Unmarshal(data, &r); err != nil || r.SessionID == "" {
			continue
		}
		start := procStartTime(r.PID)
		delta := time.Duration(r.StartedAt-start) * time.Millisecond
		if start == 0 || delta.Abs() > procStartTolerance {
			continue // stale file: pid dead or recycled
		}
		state, ok := registryStates[r.Status]
		if !ok {
			state = StateUnknown
		}
		live[r.SessionID] = liveInfo{State: state, PID: r.PID}
	}
	return live
}
