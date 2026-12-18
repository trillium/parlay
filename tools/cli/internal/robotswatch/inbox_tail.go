// parlay inbox-tail — the PUSH fast path for the inbox store. A byte-offset
// tailer of ~/data/inbox/events.jsonl (the emit stream the inbox
// create-wrapper appends to): every ~1s it reads only the bytes past a
// persisted offset, parses each new line for an inbox bead id, and calls
// inbox-dispatch immediately — sub-~1s create→dispatch latency instead of
// the poll interval. Mirrors robots-tail (tail.go); the poll daemon
// (robots-watch handler a2) stays the reconciler fallback, and
// inbox-dispatch idempotency makes a double-fire safe.
package robotswatch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/trillium/parlay/tools/cli/internal/args"
	"github.com/trillium/parlay/tools/cli/internal/help"
)

func inboxEventsPath() string {
	if p := os.Getenv("INBOX_EVENTS_FILE"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, "data", "inbox", "events.jsonl")
}

func inboxOffsetPath() string {
	return filepath.Join(stateDir(), "inbox-tail-offset")
}

var inboxCreatedIDRe = regexp.MustCompile(`^inbox-[a-z0-9]+$`)

// parseInboxCreatedID parses one emit line → an inbox bead id, or ok=false
// (malformed / not an inbox id).
func parseInboxCreatedID(line string) (id string, ok bool) {
	var ev struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return "", false
	}
	trimmed := strings.TrimSpace(ev.ID)
	if !inboxCreatedIDRe.MatchString(trimmed) {
		return "", false
	}
	return trimmed, true
}

func readInboxOffset(fallback int64) int64 {
	data, err := os.ReadFile(inboxOffsetPath())
	if err != nil {
		return fallback
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n < 0 {
		return fallback
	}
	return n
}

func writeInboxOffset(n int64) {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".inbox-tail-offset.%d.tmp", os.Getpid()))
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(n, 10)), 0o644); err != nil {
		panic(err)
	}
	if err := os.Rename(tmp, inboxOffsetPath()); err != nil {
		panic(err)
	}
}

// inboxTailDispatch is the wake-up the tail fires per new id; a var so
// tests can observe dispatches without running inbox-dispatch.
var inboxTailDispatch = dispatchInbox

func inboxSeenPath() string {
	return filepath.Join(stateDir(), "inbox-tail-seen")
}

// inboxSeen is the persisted, ordered ledger of ids the tail has already
// announced (or found already present when it started tracking). It is
// never trimmed: a rewrite can re-export every inbox bead the store holds,
// so an id dropped from the ledger is an id a reconcile would replay. It
// holds one short line per inbox bead, smaller than the events file itself.
type inboxSeen struct {
	order []string
	set   map[string]bool
}

func (s *inboxSeen) add(id string) {
	if s.set[id] {
		return
	}
	s.set[id] = true
	s.order = append(s.order, id)
}

// readInboxSeen loads the ledger. With no ledger yet (first run, or the
// first run after upgrading to a ledgered tail), it seeds from the events
// file's first `consumed` bytes (the whole file if it is now shorter):
// every id there was already behind the persisted offset, so it was
// announced (or deliberately skipped) before.
// seeded reports that no ledger was loaded, so the caller must persist one.
func readInboxSeen(eventsPath string, consumed int64) (s *inboxSeen, seeded bool) {
	s = &inboxSeen{set: map[string]bool{}}
	data, err := os.ReadFile(inboxSeenPath())
	if err == nil {
		for _, id := range strings.Split(string(data), "\n") {
			if id = strings.TrimSpace(id); id != "" {
				s.add(id)
			}
		}
		return s, false
	}
	if consumed <= 0 {
		return s, true
	}
	raw, err := os.ReadFile(eventsPath)
	if err != nil {
		return s, true
	}
	// A file now shorter than the consumed offset was rewritten (a reconcile)
	// since the pre-ledger tail last read it, so every inbox- id in it is
	// seeded as already announced rather than replayed. The tradeoff: a
	// genuinely new bead hidden by this one-time seed is not dispatched by
	// the tail, and the robots-watch a2 poll reconciler catches it instead.
	if int64(len(raw)) > consumed {
		raw = raw[:consumed]
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if id, ok := parseInboxCreatedID(line); ok {
			s.add(id)
		}
	}
	return s, true
}

func writeInboxSeen(s *inboxSeen) {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".inbox-tail-seen.%d.tmp", os.Getpid()))
	body := strings.Join(s.order, "\n")
	if body != "" {
		body += "\n"
	}
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		panic(err)
	}
	if err := os.Rename(tmp, inboxSeenPath()); err != nil {
		panic(err)
	}
}

// inboxTick is one tail pass: dispatch every genuinely new inbox-created
// id, persist the advanced offset.
//
// Only ids with the inbox- prefix are ever dispatched (parseInboxCreatedID);
// any other store's id in the feed is skipped. And an id already in the
// seen ledger is never dispatched again: when the events file is rewritten
// (a store reconnect or local-fallback reconcile re-exporting it),
// readNewLines rewinds to offset 0 and hands back the whole file, and
// without the ledger every old bead would be re-announced as new.
func inboxTick(verbose bool) {
	path := inboxEventsPath()
	fallback := int64(0)
	if info, err := os.Stat(path); err == nil {
		fallback = info.Size()
	}
	start := readInboxOffset(fallback)
	lines, offset := readNewLines(path, start)
	if len(lines) > 0 {
		seen, changed := readInboxSeen(path, start)
		for _, line := range lines {
			id, ok := parseInboxCreatedID(line)
			if !ok {
				if verbose {
					fmt.Fprintln(os.Stderr, "inbox-tail: skip line without an inbox- id")
				}
				continue
			}
			if seen.set[id] {
				if verbose {
					fmt.Fprintf(os.Stderr, "inbox-tail: skip already-announced %s\n", id)
				}
				continue
			}
			seen.add(id)
			changed = true
			inboxTailDispatch(id, verbose)
		}
		if changed {
			writeInboxSeen(seen)
		}
	}
	if offset != start {
		writeInboxOffset(offset)
	}
}

// CmdInboxTail is `parlay inbox-tail`'s entry point.
func CmdInboxTail(argv []string) {
	if help.Wanted("inbox-tail", argv) {
		return
	}
	r := args.Parse("inbox-tail", argv, []string{"--once", "--verbose"}, nil)
	verbose := r.Bool("--verbose")
	once := r.Bool("--once")

	path := inboxEventsPath()
	// First-ever run (no persisted offset) starts at EOF so history is not
	// replayed; a persisted offset resumes there, catching emits that landed
	// while we were down.
	if _, err := os.Stat(inboxOffsetPath()); os.IsNotExist(err) {
		size := int64(0)
		if info, statErr := os.Stat(path); statErr == nil {
			size = info.Size()
		}
		writeInboxOffset(size)
	}

	mode := "tailing every 1s"
	if once {
		mode = "single pass"
	}
	fmt.Fprintf(os.Stderr, "parlay inbox-tail — %s %s (fast path → inbox-dispatch)\n", mode, path)

	inboxTick(verbose)
	if once {
		return
	}
	for {
		time.Sleep(time.Second)
		inboxTickIsolated(verbose)
	}
}

// inboxTickIsolated: a single bad pass must never kill the daemon — log and continue.
func inboxTickIsolated(verbose bool) {
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "inbox-tail: pass failed (continuing): %v\n", rec)
		}
	}()
	inboxTick(verbose)
}
