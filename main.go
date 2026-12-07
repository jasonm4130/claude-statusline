// Command claude-statusline renders a powerline-styled status line for Claude Code.
// It reads one JSON payload on stdin and prints a single line to stdout.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type payload struct {
	CWD   string `json:"cwd"`
	Model struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"model"`
	Workspace struct {
		CurrentDir string `json:"current_dir"`
		ProjectDir string `json:"project_dir"`
	} `json:"workspace"`
	Effort struct {
		Level string `json:"level"`
	} `json:"effort"`
	ContextWindow *struct {
		ContextWindowSize int     `json:"context_window_size"`
		UsedPercentage    float64 `json:"used_percentage"`
		CurrentUsage      *struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"current_usage"`
	} `json:"context_window"`
	RateLimits *struct {
		FiveHour *window `json:"five_hour"`
		SevenDay *window `json:"seven_day"`
	} `json:"rate_limits"`
	TranscriptPath string       `json:"transcript_path"`
	PromptCache    *promptCache `json:"prompt_cache"`
	FastMode       bool         `json:"fast_mode"`
}

type window struct {
	UsedPercentage float64 `json:"used_percentage"`
	ResetsAt       int64   `json:"resets_at"`
}

// Palette (24-bit truecolor), theme: Cyber-Monokai.
type rgb struct{ r, g, b uint8 }

var (
	bgOdd  = rgb{0x17, 0x18, 0x15}
	bgEven = rgb{0x2E, 0x2F, 0x29}

	idDir   = rgb{0x75, 0x71, 0x5E}
	txtDir  = rgb{0xC8, 0xC8, 0xC2}
	idGit   = rgb{0xF9, 0x26, 0x72}
	idModel = rgb{0xAE, 0x81, 0xFF}
	idCtx   = rgb{0xA6, 0xE2, 0x2E}
	idLimit = rgb{0x66, 0xD9, 0xEF}
	idCache = rgb{0xFD, 0x97, 0x1F}

	bgWarm  = rgb{0x3A, 0x35, 0x20}
	fgWarm  = rgb{0xE6, 0xDB, 0x74}
	sepWarm = rgb{0x7F, 0x77, 0x42}
	bgCrit  = rgb{0xF9, 0x26, 0x72}
	fgCrit  = rgb{0xFF, 0xFF, 0xFF}
	sepCrit = rgb{0xC7, 0x1F, 0x5B}
)

// sep is the filled diagonal between segments of different backgrounds.
// Between two segments that share one, a filled wedge in a darker shade reads
// as a notch, so they get the thin diagonal instead, in a line colour.
const (
	sep     = "\ue0bc"
	sepThin = "\ue0bd"
)

type state int

const (
	stateNormal state = iota
	stateWarming
	stateCritical
)

type segment struct {
	text  string
	id    rgb // identity colour (kept for future accents; text fg carries identity)
	fg    rgb // text colour
	state state
}

// Set by the linker at release time; a local build reports "dev".
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	showLimits := true
	for _, arg := range os.Args[1:] {
		switch arg {
		case "--version", "-v", "version":
			fmt.Printf("claude-statusline %s (%s, built %s)\n", version, commit, date)
			os.Exit(0)
		case "--no-limits":
			showLimits = false
		}
	}
	out := render(showLimits)
	_, _ = fmt.Fprintln(os.Stdout, out)
	os.Exit(0)
}

func render(showLimits bool) string {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fallback()
	}
	saveSnapshot(data)
	var p payload
	if err := json.Unmarshal(data, &p); err != nil {
		return fallback()
	}
	segs := build(&p, showLimits)
	if len(segs) == 0 {
		return fallback()
	}
	return draw(segs)
}

func fallback() string {
	wd := os.Getenv("PWD")
	if wd == "" {
		wd, _ = os.Getwd()
	}
	if wd == "" {
		return ""
	}
	return dirLabel(wd)
}

func dirLabel(dir string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if filepath.Clean(dir) == filepath.Clean(home) {
			return "~"
		}
	}
	return filepath.Base(filepath.Clean(dir))
}

func build(p *payload, showLimits bool) []segment {
	var segs []segment

	dir := p.Workspace.CurrentDir
	if dir == "" {
		dir = p.CWD
	}
	if dir != "" {
		segs = append(segs, segment{iconDir + dirLabel(dir), idDir, txtDir, stateNormal})
	}

	if dir != "" {
		if b, ok := gitBranch(dir); ok {
			if cachedGitDirty(dir) {
				b += dirtyMark
			}
			segs = append(segs, segment{iconBranch + b, idGit, idGit, stateNormal})
		}
	}

	var tail []byte
	if p.TranscriptPath != "" {
		tail, _ = readTail(p.TranscriptPath, transcriptTailBytes)
	}

	last, haveLast := lastTurn(p.TranscriptPath, tail)
	if s, ok := modelSegment(p, last, haveLast); ok {
		segs = append(segs, withFastMode(p, withAgentCount(s, last, haveLast)))
	}

	if s, ok := contextSegment(p); ok {
		segs = append(segs, s)
	}
	if s, ok := cacheSegmentFor(p, tail, time.Now()); ok {
		segs = append(segs, s)
	}
	hist := trackPaceFor(p, time.Now())
	if showLimits {
		segs = append(segs, limitSegmentsWith(p, time.Now(), hist)...)
	}
	return segs
}

func effortAbbrev(level string) string {
	switch strings.ToLower(level) {
	case "low":
		return "low"
	case "medium":
		return "med"
	case "high":
		return "high"
	case "xhigh":
		return "xhi"
	case "max":
		return "max"
	}
	return ""
}

// Who spoke last.
//
// The payload names the session model, so it does not move while a subagent
// works. The transcript does: a subagent writes its own file under
// <transcript>/subagents, and every assistant record there carries the agent
// type, the model and the effort. Comparing the newest assistant record in the
// main transcript against the newest one in the freshest subagent file answers
// which agent produced the last turn.
//
// That is a claim about the past, so it survives a frozen render the way the
// cache clock does. A live "a subagent is running now" badge would not: the
// statusline is called on state change, never on a timer, so the badge would
// outlive the agent. When the subagent finishes the main agent speaks again,
// which re-renders, and the segment flips back on its own.
//
// Parallel agents: the newest record wins, so a fan-out of four names
// whichever of them wrote last; agents.go appends how many there were.
type turn struct {
	at      time.Time
	agent   string // attributionAgent; empty for the main agent
	model   string // model ID, for example "claude-sonnet-5"
	effort  string
	advisor string // advisorModel: the model behind the advisor tool
	agents  int    // subagent files written since the main agent's last turn; see agents.go
}

// parseLastTurn scans transcript lines newest-first for the last assistant
// record and reports who wrote it.
func parseLastTurn(tail []byte) (turn, bool) {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var rec struct {
			Type             string `json:"type"`
			Timestamp        string `json:"timestamp"`
			Effort           string `json:"effort"`
			AdvisorModel     string `json:"advisorModel"`
			AttributionAgent string `json:"attributionAgent"`
			Message          struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		if rec.Type != "assistant" || rec.Message.Model == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, rec.Timestamp)
		if err != nil {
			continue
		}
		return turn{at: at, agent: rec.AttributionAgent, model: rec.Message.Model, effort: rec.Effort, advisor: rec.AdvisorModel}, true
	}
	return turn{}, false
}

// subagentTurn returns the newest subagent turn of this session, if one landed
// after the main agent's last turn. Workflow agents nest one level deeper than
// plain ones, so both layouts are globbed. Modification time picks the file to
// read, because it is never earlier than the newest record inside it, and the
// record timestamp then decides the winner.
func subagentTurn(transcript string, after time.Time) (turn, bool) {
	root := strings.TrimSuffix(transcript, ".jsonl") + "/subagents"
	paths, _ := filepath.Glob(filepath.Join(root, "agent-*.jsonl"))
	nested, _ := filepath.Glob(filepath.Join(root, "workflows", "*", "agent-*.jsonl"))
	paths = append(paths, nested...)

	newest, newestAt, agents := "", after, 0
	for _, path := range paths {
		fi, err := os.Stat(path)
		if err != nil || !fi.ModTime().After(after) {
			continue
		}
		agents++
		if fi.ModTime().After(newestAt) {
			newest, newestAt = path, fi.ModTime()
		}
	}
	if newest == "" {
		return turn{}, false
	}
	tail, ok := readTail(newest, transcriptTailBytes)
	if !ok {
		return turn{}, false
	}
	t, ok := parseLastTurn(tail)
	if !ok || t.agent == "" || !t.at.After(after) {
		return turn{}, false
	}
	t.agents = agents
	return t, true
}

// lastTurn needs the main agent's own last turn as the comparison point. With
// no readable main turn there is nothing to compare against, and every subagent
// file in the session would qualify, however long ago it finished.
func lastTurn(transcript string, tail []byte) (turn, bool) {
	if transcript == "" {
		return turn{}, false
	}
	main, ok := parseLastTurn(tail)
	if !ok {
		return turn{}, false
	}
	if sub, ok := subagentTurn(transcript, main.at); ok {
		return sub, true
	}
	return main, true
}

// shortModel reduces a model ID to the family name the payload's display name
// would have given: "claude-sonnet-5" and "claude-haiku-4-5-20251001" both
// shorten the way "Sonnet 5" and "Haiku 4.5" do.
func shortModel(id string) string {
	s := strings.ToLower(strings.TrimPrefix(id, "claude-"))
	if i := strings.IndexAny(s, "-["); i > 0 {
		s = s[:i]
	}
	return s
}

// subagentMark distinguishes a subagent turn from a main-agent one at a glance,
// so "sonnet" on the line is never read as the session model.
const subagentMark = "\u2937 "

// Agent names are free text: a workflow step can label itself with a whole file
// path. The line already carries six other segments, so the name is bounded.
const agentNameMax = 12

func agentLabel(name string) string {
	name = strings.ToLower(name)
	r := []rune(name)
	if len(r) <= agentNameMax {
		return name
	}
	return string(r[:agentNameMax]) + "…"
}

// modelSegment names the model that produced the last turn. The advisor model
// is left off: it is set once per session, so it would repeat all day.
func modelSegment(p *payload, t turn, haveTurn bool) (segment, bool) {
	family, effort := "", p.Effort.Level
	if f := strings.Fields(p.Model.DisplayName); len(f) > 0 {
		family = strings.ToLower(f[0])
	}
	name := family
	if haveTurn && t.agent != "" {
		family = shortModel(t.model)
		name = subagentMark + agentLabel(t.agent) + "·" + family
		effort = t.effort
	}
	if name == "" {
		return segment{}, false
	}
	if e := effortAbbrev(effort); e != "" {
		name += "·" + e
	}
	return segment{iconModel + name, idModel, idModel, stateNormal}, true
}

// gitBranch resolves the current branch by reading .git/HEAD directly.
func gitBranch(dir string) (string, bool) {
	gitDir, ok := findGitDir(dir)
	if !ok {
		return "", false
	}
	b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", false
	}
	head := strings.TrimSpace(string(b))
	if ref, found := strings.CutPrefix(head, "ref: "); found {
		return strings.TrimPrefix(ref, "refs/heads/"), true
	}
	if len(head) >= 7 {
		return head[:7], true
	}
	return "", false
}

func findGitDir(dir string) (string, bool) {
	d := filepath.Clean(dir)
	for {
		candidate := filepath.Join(d, ".git")
		if fi, err := os.Stat(candidate); err == nil {
			if fi.IsDir() {
				return candidate, true
			}
			// Worktree/submodule: a file containing "gitdir: <path>".
			b, err := os.ReadFile(candidate)
			if err != nil {
				return "", false
			}
			target, found := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
			if !found {
				return "", false
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(d, target)
			}
			return filepath.Clean(target), true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", false
		}
		d = parent
	}
}

func gitDirty(dir string) bool {
	dirty, _ := gitStatusDirty(dir)
	return dirty
}

// gitStatusDirty reports ok=false when git failed or timed out, so a caller
// that caches the answer never caches a guess.
func gitStatusDirty(dir string) (dirty, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", dir, "status", "--porcelain", "--untracked-files=no")
	out, err := cmd.Output()
	if err != nil {
		return false, false
	}
	return len(strings.TrimSpace(string(out))) > 0, true
}

func contextSegment(p *payload) (segment, bool) {
	cw := p.ContextWindow
	if cw == nil || cw.CurrentUsage == nil {
		return segment{}, false
	}
	u := cw.CurrentUsage
	used := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
	target := autoCompactTarget(p.Model.ID)
	if target <= 0 {
		target = cw.ContextWindowSize
	} else if cw.ContextWindowSize > 0 && target > cw.ContextWindowSize {
		target = cw.ContextWindowSize
	}
	if target <= 0 {
		return segment{}, false
	}
	pct := float64(used) / float64(target) * 100
	text := fmt.Sprintf("%s%d%%", iconContext, int(math.Round(pct)))
	fg, st := threshold(pct, idCtx)
	return segment{text, idCtx, fg, st}, true
}

func roundK(v int) int {
	return int(math.Round(float64(v) / 1000))
}

// autoCompactTarget resolves the auto-compact window the way Claude Code does:
// the env override, then the model's own modelSettings entry, then the global
// autoCompactWindow, read from CLAUDE_CONFIG_DIR when a session runs under one.
func autoCompactTarget(modelID string) int {
	if v := os.Getenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return 0
		}
		dir = filepath.Join(home, ".claude")
	}
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return 0
	}
	var s struct {
		AutoCompactWindow float64 `json:"autoCompactWindow"`
		ModelSettings     map[string]struct {
			AutoCompactWindow float64 `json:"autoCompactWindow"`
		} `json:"modelSettings"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return 0
	}
	base, _, _ := strings.Cut(modelID, "[")
	for _, id := range []string{modelID, base} {
		if m, ok := s.ModelSettings[id]; ok && m.AutoCompactWindow > 0 {
			return int(m.AutoCompactWindow)
		}
	}
	return int(s.AutoCompactWindow)
}

// Prompt-cache expiry.
//
// Claude Code runs the statusLine command on state change, never on a timer:
// measured idle, it goes 60+ seconds between invocations. So anything rendered
// here must stay TRUE while frozen, which rules out a countdown ("4:32 left")
// and rules out a warm/expired badge — both silently become lies the moment the
// session goes quiet, and quiet is exactly when you want to know.
//
// An absolute clock time survives the freeze: "cache→22:56" is still true at
// 23:30, because the arithmetic happened once and does not decay. The one claim
// that is safe to make is the negative one — expiry only moves forward when a
// new request lands, and a new request re-renders, so "cold" stays true once
// shown.
const transcriptTailBytes = 512 * 1024

type usageEntry struct {
	at  time.Time
	ttl time.Duration
}

// readTail returns up to limit bytes from the end of path, dropping the partial
// first line so every line handed back is whole.
func readTail(path string, limit int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, false
	}
	start := int64(0)
	if fi.Size() > limit {
		start = fi.Size() - limit
	}
	buf := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return nil, false
	}
	if start > 0 {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	return buf, true
}

// parseLastUsage scans transcript lines newest-first for the cache clock: the
// timestamp comes from the most recent request (a cache read refreshes the
// entry's TTL), while the tier comes from the most recent request that actually
// wrote a cache entry — a pure-read request reports neither ephemeral field.
func parseLastUsage(tail []byte) (usageEntry, bool) {
	lines := bytes.Split(tail, []byte("\n"))
	var at time.Time
	var ttl time.Duration
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var rec struct {
			Timestamp string `json:"timestamp"`
			Message   struct {
				Usage *struct {
					CacheCreation *struct {
						Ephemeral1h int `json:"ephemeral_1h_input_tokens"`
						Ephemeral5m int `json:"ephemeral_5m_input_tokens"`
					} `json:"cache_creation"`
				} `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &rec); err != nil || rec.Message.Usage == nil {
			continue
		}
		if at.IsZero() {
			t, err := time.Parse(time.RFC3339, rec.Timestamp)
			if err != nil {
				continue
			}
			at = t
		}
		if cc := rec.Message.Usage.CacheCreation; cc != nil {
			switch {
			case cc.Ephemeral1h > 0:
				ttl = time.Hour
			case cc.Ephemeral5m > 0:
				ttl = 5 * time.Minute
			}
		}
		if ttl > 0 {
			break
		}
	}
	if at.IsZero() || ttl == 0 {
		return usageEntry{}, false
	}
	return usageEntry{at, ttl}, true
}

func cacheSegment(tail []byte, now time.Time) (segment, bool) {
	e, ok := parseLastUsage(tail)
	if !ok {
		return segment{}, false
	}
	expiry := e.at.Add(e.ttl)
	if !now.Before(expiry) {
		return segment{iconCache + "cold", idCache, fgWarm, stateWarming}, true
	}
	return segment{iconCache + expiry.Local().Format("15:04"), idCache, idCache, stateNormal}, true
}

// Pace.
//
// Each window has a known length, so resets_at fixes its start and the fraction
// already elapsed is arithmetic. Dividing used% by that fraction projects where
// the window lands at reset if the average burn so far continues: under 100% is
// headroom, over 100% means the cap arrives before the reset does.
//
// Like the cache clock this render can sit frozen for minutes, but the drift is
// safe here. While idle, elapsed grows and used does not, so the true projection
// only ever falls — a stale reading overstates the burn and never invites spend
// the window cannot cover.
const (
	fiveHourLen = 5 * time.Hour
	sevenDayLen = 7 * 24 * time.Hour
	// Under this much of a window elapsed, used/elapsed is dominated by
	// whatever landed in the first few minutes and projects noise.
	paceFloor = 0.05
	// The weekly window needs a full day: before that, used/elapsed spreads
	// working hours over a clock that also counts the night, and reads high.
	paceFloorWeek = 1.0 / 7
)

// elapsedFraction is how far into the window now is, or false when that is
// under the floor and too early to project from.
func elapsedFraction(w *window, length time.Duration, now time.Time) (time.Duration, float64, bool) {
	if w == nil || w.ResetsAt <= 0 {
		return 0, 0, false
	}
	floor := paceFloor
	if length == sevenDayLen {
		floor = paceFloorWeek
	}
	elapsed := length - time.Unix(w.ResetsAt, 0).Sub(now)
	e := float64(elapsed) / float64(length)
	if e < floor || e > 1 {
		return 0, 0, false
	}
	return elapsed, e, true
}

func projected(w *window, length time.Duration, now time.Time) (float64, bool) {
	_, e, ok := elapsedFraction(w, length, now)
	if !ok {
		return 0, false
	}
	return math.Min(w.UsedPercentage/e, 999), true
}

// cumulativeRate is the average burn since the window opened, in percent per
// second.
func cumulativeRate(w *window, length time.Duration, now time.Time) (float64, bool) {
	elapsed, _, ok := elapsedFraction(w, length, now)
	if !ok {
		return 0, false
	}
	return w.UsedPercentage / elapsed.Seconds(), true
}

// Each window renders as its own segment so it can carry its own colour: a hot
// five-hour window should not repaint a healthy weekly one, and vice versa.
func limitSegments(p *payload, now time.Time) []segment {
	return limitSegmentsWith(p, now, nil)
}

// limitSegmentsWith takes the sampled history (pace.go); nil means cumulative.
func limitSegmentsWith(p *payload, now time.Time, hist paceHist) []segment {
	rl := p.RateLimits
	if rl == nil {
		return nil
	}
	var segs []segment
	if s, ok := limitWindow("7d", rl.SevenDay, sevenDayLen, now, hist["7d"]); ok {
		segs = append(segs, s)
	}
	if s, ok := limitWindow("5h", rl.FiveHour, fiveHourLen, now, hist["5h"]); ok {
		segs = append(segs, s)
	}
	return segs
}

// overPace marks a window whose projection has passed the cap. Colour alone
// cannot carry that: the warming amber also means "used a lot", the two
// conditions are different, and a glyph survives a colourblind reader and a
// terminal with a mangled palette.
const overPace = "\u25b2 "

// limitWindow renders one window in one of three forms, whichever rate fed it:
// "▲ 62% cap 15:40" when the cap lands before the reset, "13→32%" when it does
// not, and "13%" when there is nothing to project from.
func limitWindow(label string, w *window, length time.Duration, now time.Time, hist []sample) (segment, bool) {
	if w == nil {
		return segment{}, false
	}
	st := stateOf(w.UsedPercentage)
	used := limitIcon(label) + strconv.Itoa(int(math.Round(w.UsedPercentage)))
	text := used + "%"
	if proj, capAt, hasCap, ok := paceProjection(label, w, length, hist, now); ok {
		if hasCap {
			text += " cap " + capLabel(capAt, now)
		} else {
			text = fmt.Sprintf("%s\u2192%d%%", used, int(math.Round(proj)))
		}
		if hasCap || proj >= 100 {
			text = overPace + text
			if st < stateWarming {
				st = stateWarming
			}
		}
	}
	return segment{text, idLimit, stateFG(st, idLimit), st}, true
}

func stateOf(pct float64) state {
	switch {
	case pct >= 85:
		return stateCritical
	case pct >= 60:
		return stateWarming
	default:
		return stateNormal
	}
}

func stateFG(st state, normal rgb) rgb {
	switch st {
	case stateCritical:
		return fgCrit
	case stateWarming:
		return fgWarm
	}
	return normal
}

func threshold(pct float64, normal rgb) (fg rgb, st state) {
	st = stateOf(pct)
	return stateFG(st, normal), st
}

func fg(c rgb) string { return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c.r, c.g, c.b) }
func bg(c rgb) string { return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", c.r, c.g, c.b) }

// segBG resolves a segment's background: threshold states override the
// alternating charcoals, which alternate by render position among present
// segments.
func segBG(s segment, i int) rgb {
	switch s.state {
	case stateCritical:
		return bgCrit
	case stateWarming:
		return bgWarm
	}
	if i%2 == 0 {
		return bgOdd
	}
	return bgEven
}

func draw(segs []segment) string {
	var b strings.Builder
	bgs := make([]rgb, len(segs))
	for i, s := range segs {
		bgs[i] = segBG(s, i)
	}
	for i, s := range segs {
		b.WriteString(bg(bgs[i]))
		if s.state == stateCritical {
			b.WriteString(fg(s.fg) + "\x1b[1m " + s.text + " \x1b[22m")
		} else {
			b.WriteString(" " + fg(s.fg) + s.text + " ")
		}
		if i+1 < len(segs) {
			chev, glyph := bgs[i], sep
			if chev == bgs[i+1] {
				switch s.state {
				case stateCritical:
					chev, glyph = sepCrit, sepThin
				case stateWarming:
					chev, glyph = sepWarm, sepThin
				}
			}
			b.WriteString(bg(bgs[i+1]) + fg(chev) + glyph)
		} else {
			b.WriteString("\x1b[0m" + fg(bgs[i]) + sep + "\x1b[0m")
		}
	}
	return b.String()
}
