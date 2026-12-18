package robotswatch

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// inbox-tail: PUSH fast path for the inbox store — mirrors robots-tail.
// A byte-offset tailer of ~/data/inbox/events.jsonl parses each new line
// for an inbox bead id and calls inbox-dispatch immediately. These tests
// pin the parse + offset behavior before the command exists.

func TestParseInboxCreatedIDExtractsInboxID(t *testing.T) {
	id, ok := parseInboxCreatedID(`{"id":"inbox-eq2s","created_at":"2026-09-11T16:38:18Z","source":"inbox-create"}`)
	if !ok || id != "inbox-eq2s" {
		t.Fatalf("got (%q, %v)", id, ok)
	}
}

func TestParseInboxCreatedIDRejectsInvalid(t *testing.T) {
	cases := []string{
		`{"id":"robots-aaa"}`,
		`{"id":"task-abc"}`,
		"not json",
		`{"created_at":"x"}`,
		`{"id":"inbox-"}`,
		`{"id":"inbox-ABC"}`,
	}
	for _, c := range cases {
		if _, ok := parseInboxCreatedID(c); ok {
			t.Fatalf("expected reject for %q", c)
		}
	}
}

func TestInboxEventsPathDefaultsToInboxEmitFile(t *testing.T) {
	t.Setenv("INBOX_EVENTS_FILE", "")
	if got := inboxEventsPath(); !endsWith(got, "data/inbox/events.jsonl") {
		t.Fatalf("got %q", got)
	}
}

func TestInboxEventsPathHonorsEnv(t *testing.T) {
	t.Setenv("INBOX_EVENTS_FILE", "/tmp/custom-inbox-events.jsonl")
	if got := inboxEventsPath(); got != "/tmp/custom-inbox-events.jsonl" {
		t.Fatalf("got %q", got)
	}
}

func TestInboxOffsetPathIsSeparateFromRobotsTail(t *testing.T) {
	if inboxOffsetPath() == offsetPath() {
		t.Fatalf("inbox tail must not share the robots tail offset file")
	}
}

func endsWith(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}

// inboxTailHarness isolates the tail's state dir and events file and
// records every dispatch instead of running inbox-dispatch.
func inboxTailHarness(t *testing.T) (events string, dispatched *[]string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PARLAY_STATE_HOME", filepath.Join(dir, "state"))
	events = filepath.Join(dir, "events.jsonl")
	t.Setenv("INBOX_EVENTS_FILE", events)
	got := []string{}
	prev := inboxTailDispatch
	inboxTailDispatch = func(id string, _ bool) { got = append(got, id) }
	t.Cleanup(func() { inboxTailDispatch = prev })
	return events, &got
}

func eventLines(ids ...string) string {
	var b strings.Builder
	for _, id := range ids {
		b.WriteString(`{"id":"` + id + `","created_at":"2026-12-17T00:00:00Z","source":"inbox-create"}` + "\n")
	}
	return b.String()
}

// startInboxTailAtEOF mirrors CmdInboxTail's first run: offset pinned to EOF.
func startInboxTailAtEOF(t *testing.T, events string) {
	t.Helper()
	info, err := os.Stat(events)
	size := int64(0)
	if err == nil {
		size = info.Size()
	}
	writeInboxOffset(size)
}

// robots-vl3yi: other stores' ids replayed into the feed (task-, brain-,
// robots-, review-, lifespan-, scratch-, project-) must never be announced.
func TestInboxTickNeverDispatchesNonInboxIDs(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, "")
	startInboxTailAtEOF(t, events)

	mustAppendFile(t, events, eventLines(
		"task-fe09x3", "brain-abc", "robots-zo81r", "review-q1", "lifespan-x9",
		"scratch-7", "project-uanp", "inbox-new1",
	))
	inboxTick(false)

	if want := []string{"inbox-new1"}; !reflect.DeepEqual(*dispatched, want) {
		t.Fatalf("dispatched %v, want %v", *dispatched, want)
	}
}

// A store reconnect / local-fallback reconcile rewrites the events file
// (it shrinks, so the tail rewinds to offset 0 and re-reads it all). With
// the same inbox beads as before, nothing is announced.
func TestInboxTickReconcileWithUnchangedBeadsAnnouncesNothing(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, "")
	startInboxTailAtEOF(t, events)

	mustAppendFile(t, events, eventLines("inbox-aaa", "inbox-bbb", "inbox-ccc"))
	inboxTick(false)
	if want := []string{"inbox-aaa", "inbox-bbb", "inbox-ccc"}; !reflect.DeepEqual(*dispatched, want) {
		t.Fatalf("first pass dispatched %v, want %v", *dispatched, want)
	}
	*dispatched = nil

	// Reconcile: file rewritten smaller, same inbox beads plus other stores' ids.
	mustWriteFile(t, events, `{"id":"inbox-ccc"}`+"\n"+`{"id":"task-c0v9kb"}`+"\n"+`{"id":"inbox-aaa"}`+"\n")
	inboxTick(false)
	// …and again, grown back past the old offset by a second replay wave.
	mustAppendFile(t, events, eventLines("inbox-bbb", "inbox-aaa", "project-3iye", "inbox-ccc"))
	inboxTick(false)

	if len(*dispatched) != 0 {
		t.Fatalf("reconcile re-announced %v, want nothing", *dispatched)
	}
}

// Only genuinely new ids go out after a reconcile.
func TestInboxTickReconcileAnnouncesOnlyGenuinelyNewIDs(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, "")
	startInboxTailAtEOF(t, events)

	mustAppendFile(t, events, eventLines("inbox-aaa", "inbox-bbb"))
	inboxTick(false)
	*dispatched = nil

	mustWriteFile(t, events, `{"id":"inbox-aaa"}`+"\n"+`{"id":"inbox-zzz"}`+"\n")
	inboxTick(false)

	if want := []string{"inbox-zzz"}; !reflect.DeepEqual(*dispatched, want) {
		t.Fatalf("dispatched %v, want %v", *dispatched, want)
	}
}

// Upgrading onto a host whose tail has a persisted offset but no ledger:
// beads already behind the offset count as present, so a reconcile right
// after the upgrade does not replay them.
func TestInboxTickSeedsLedgerFromConsumedPrefixOnUpgrade(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, eventLines("inbox-old1", "inbox-old2", "task-oxsbt"))
	startInboxTailAtEOF(t, events) // consumed by a pre-ledger tail
	if _, err := os.Stat(inboxSeenPath()); !os.IsNotExist(err) {
		t.Fatalf("expected no ledger before first tick, stat err=%v", err)
	}

	mustAppendFile(t, events, eventLines("inbox-new1"))
	inboxTick(false)
	if want := []string{"inbox-new1"}; !reflect.DeepEqual(*dispatched, want) {
		t.Fatalf("first ledgered pass dispatched %v, want %v", *dispatched, want)
	}
	*dispatched = nil

	mustWriteFile(t, events, `{"id":"inbox-old2"}`+"\n"+`{"id":"inbox-new1"}`+"\n"+`{"id":"inbox-old1"}`+"\n")
	inboxTick(false)

	if len(*dispatched) != 0 {
		t.Fatalf("post-upgrade reconcile re-announced %v, want nothing", *dispatched)
	}
}

// The same id twice in one read is announced once.
func TestInboxTickDedupesWithinOnePass(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, "")
	startInboxTailAtEOF(t, events)

	mustAppendFile(t, events, eventLines("inbox-dup", "inbox-dup"))
	inboxTick(false)

	if want := []string{"inbox-dup"}; !reflect.DeepEqual(*dispatched, want) {
		t.Fatalf("dispatched %v, want %v", *dispatched, want)
	}
}

// A reconcile re-exporting more inbox beads than any fixed ledger cap
// would hold must still replay none of them.
func TestInboxTickReconcileOfManyBeadsReplaysNothing(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, "")
	startInboxTailAtEOF(t, events)

	const n = 5000
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "inbox-a" + strconv.Itoa(i)
	}
	mustAppendFile(t, events, eventLines(ids...))
	inboxTick(false)
	if len(*dispatched) != n {
		t.Fatalf("first pass dispatched %d ids, want %d", len(*dispatched), n)
	}
	*dispatched = nil

	var b strings.Builder
	for _, id := range ids {
		b.WriteString(`{"id":"` + id + `"}` + "\n")
	}
	mustWriteFile(t, events, b.String())
	inboxTick(false)

	if len(*dispatched) != 0 {
		t.Fatalf("reconcile of %d beads re-announced %d of them, want none", n, len(*dispatched))
	}
}

// Upgrading onto a host with a pre-ledger offset and no ledger, then a
// reconcile that rewrites the file shorter while re-exporting old inbox
// beads, must replay none of them.
func TestInboxTickUpgradeThenShrinkingReconcileReplaysNothing(t *testing.T) {
	events, dispatched := inboxTailHarness(t)
	mustWriteFile(t, events, eventLines("inbox-old1", "inbox-old2", "inbox-old3", "task-oxsbt"))
	startInboxTailAtEOF(t, events)

	mustWriteFile(t, events, `{"id":"inbox-old3"}`+"\n"+`{"id":"task-oxsbt"}`+"\n"+`{"id":"inbox-old1"}`+"\n")
	inboxTick(false)

	if len(*dispatched) != 0 {
		t.Fatalf("post-upgrade shrinking reconcile re-announced %v, want nothing", *dispatched)
	}
	if _, err := os.Stat(inboxSeenPath()); err != nil {
		t.Fatalf("expected a seeded ledger after the reconcile, stat err=%v", err)
	}
}
