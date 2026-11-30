package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"player2/internal/library"
	"player2/internal/meta"
	"player2/internal/queue"
)

// testScanner is a small in-memory Scanner used by the browser tests.
type testScanner struct {
	dirs      map[string][]library.Entry
	cues      map[string][]library.Entry
	walks     map[string][]library.Entry
	dirErr    map[string]error
	cueErr    map[string]error
	resolve   func(cuePath string, track int) (library.Entry, error)
	dirCalls  int
	cueCalls  int
	walkCalls int
}

func (s *testScanner) ReadDir(_ context.Context, dir string) ([]library.Entry, error) {
	s.dirCalls++
	if err := s.dirErr[dir]; err != nil {
		return nil, err
	}
	return append([]library.Entry(nil), s.dirs[dir]...), nil
}

func (s *testScanner) ReadCue(_ context.Context, cuePath string) ([]library.Entry, error) {
	s.cueCalls++
	if err := s.cueErr[cuePath]; err != nil {
		return nil, err
	}
	return append([]library.Entry(nil), s.cues[cuePath]...), nil
}

func (s *testScanner) Walk(_ context.Context, dir string) ([]library.Entry, error) {
	s.walkCalls++
	return append([]library.Entry(nil), s.walks[dir]...), nil
}

func (s *testScanner) ResolveCueTrack(_ context.Context, cuePath string, track int) (library.Entry, error) {
	if s.resolve != nil {
		return s.resolve(cuePath, track)
	}
	return library.Entry{}, fmt.Errorf("no resolver for %s track %d", cuePath, track)
}

func newBrowserModel(t *testing.T, scanner Scanner) (*Model, *fakePlayer) {
	t.Helper()
	fp := newFakePlayer()
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = scanner
		opts.Player = fp
		opts.StartDir = "/music"
	})
	m = resize(t, m, 100, 30)
	return m, fp
}

func newBrowserModelWithPlayer(t *testing.T, scanner Scanner, player Player) *Model {
	t.Helper()
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = scanner
		opts.Player = player
		opts.StartDir = "/music"
	})
	return resize(t, m, 100, 30)
}

// controlledPlayer records Play calls and optionally blocks until released.
type controlledPlayer struct {
	*fakePlayer
	started chan struct{}
	release chan struct{}
	playErr error
	calls   int
}

func newControlledPlayer() *controlledPlayer {
	return &controlledPlayer{
		fakePlayer: newFakePlayer(),
		started:    make(chan struct{}, 1),
		release:    make(chan struct{}),
	}
}

func (p *controlledPlayer) Play(item queue.Item) error {
	p.calls++
	select {
	case p.started <- struct{}{}:
	default:
	}
	if p.release != nil {
		<-p.release
	}
	if p.playErr != nil {
		return p.playErr
	}
	return p.fakePlayer.Play(item)
}

func pressForCmd(t *testing.T, m *Model, msg tea.KeyPressMsg) (*Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	updated, ok := next.(*Model)
	if !ok {
		t.Fatalf("Update returned %T, want *Model", next)
	}
	return updated, cmd
}

func applyBrowserCmd(t *testing.T, m *Model, cmd tea.Cmd) *Model {
	t.Helper()
	if cmd == nil {
		t.Fatal("command is nil")
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			m = applyBrowserFollow(t, m, sub)
		}
		return m
	}
	next, follow := m.Update(msg)
	updated, ok := next.(*Model)
	if !ok {
		t.Fatalf("Update returned %T, want *Model", next)
	}
	return applyBrowserFollow(t, updated, follow)
}

// applyBrowserFollow drives follow-up command trees, including batches of
// probing, persistence, and playback commands.
func applyBrowserFollow(t *testing.T, m *Model, cmd tea.Cmd) *Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			m = applyBrowserFollow(t, m, sub)
		}
		return m
	}
	next, follow := m.Update(msg)
	updated, ok := next.(*Model)
	if !ok {
		t.Fatalf("Update returned %T, want *Model", next)
	}
	return applyBrowserFollow(t, updated, follow)
}

// runAsyncCmd executes a command tree concurrently and delivers every leaf
// message to out. It is used by tests where Play blocks until released.
func runAsyncCmd(cmd tea.Cmd, out chan<- tea.Msg) {
	go func() {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				runAsyncCmd(sub, out)
			}
			return
		}
		out <- msg
	}()
}

func audioEntry(name, path string) library.Entry {
	return library.Entry{Kind: library.KindAudio, Name: name, Path: path}
}

func cueTrackEntry(name, path, cuePath string, track int, start, duration time.Duration) library.Entry {
	return library.Entry{
		Kind:     library.KindCueTrack,
		Name:     name,
		Path:     path,
		CuePath:  cuePath,
		TrackNo:  track,
		Start:    start,
		Duration: duration,
		Meta: meta.Info{
			Title:    name,
			Artist:   "Artist",
			Album:    "Album",
			TrackNo:  track,
			Duration: duration,
		},
	}
}

func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

const testCueSheet = `PERFORMER "Artist"
TITLE "Album"
FILE "song.flac" WAVE
  TRACK 01 AUDIO
    TITLE "One"
    PERFORMER "Artist"
    INDEX 01 00:00:00
  TRACK 02 AUDIO
    TITLE "Two"
    PERFORMER "Artist"
    INDEX 01 03:00:00
`

func TestBrowserEnterDirectoryAndBackRestoresPosition(t *testing.T) {
	entries := make([]library.Entry, 10)
	for i := range entries {
		entries[i] = audioEntry(fmt.Sprintf("track%02d.flac", i), fmt.Sprintf("/music/track%02d.flac", i))
	}
	entries[6] = library.Entry{Kind: library.KindDir, Name: "Album", Path: "/music/Album"}
	sc := &testScanner{dirs: map[string][]library.Entry{
		"/music":       entries,
		"/music/Album": {audioEntry("inside.flac", "/music/Album/inside.flac")},
	}}
	m, _ := newBrowserModel(t, sc)
	m = resize(t, m, 80, 10)
	m.browserEntries = entries
	m.browserSelected = 6
	m.browserOffset = 3

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserPath != "/music/Album" {
		t.Fatalf("browserPath = %q, want /music/Album", m.browserPath)
	}
	if len(m.browserEntries) != 1 {
		t.Fatalf("entries after descend = %d, want 1", len(m.browserEntries))
	}
	if len(m.browserStack) != 1 {
		t.Fatalf("stack depth = %d, want 1", len(m.browserStack))
	}

	m, cmd = pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserPath != "/music" {
		t.Errorf("browserPath after back = %q, want /music", m.browserPath)
	}
	if m.browserSelected != 6 {
		t.Errorf("selected after back = %d, want 6", m.browserSelected)
	}
	if m.browserOffset != 3 {
		t.Errorf("offset after back = %d, want 3", m.browserOffset)
	}
	if len(m.browserStack) != 0 {
		t.Errorf("stack depth after back = %d, want 0", len(m.browserStack))
	}
}

func TestBrowserBackAtStartNavigatesToParent(t *testing.T) {
	parentEntries := []library.Entry{
		audioEntry("song.flac", "/music/song.flac"),
		{Kind: library.KindDir, Name: "Album", Path: "/music/Album"},
	}
	sc := &testScanner{dirs: map[string][]library.Entry{
		"/music": parentEntries,
	}}
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = sc
		opts.Player = newFakePlayer()
		opts.StartDir = "/music/Album"
	})
	m = resize(t, m, 80, 10)
	m.browserEntries = []library.Entry{audioEntry("inside.flac", "/music/Album/inside.flac")}
	m.browserEntriesPath = "/music/Album"

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)

	if m.browserPath != "/music" {
		t.Fatalf("browserPath after back at start = %q, want /music", m.browserPath)
	}
	if m.browserEntriesPath != "/music" {
		t.Errorf("browserEntriesPath = %q, want /music", m.browserEntriesPath)
	}
	if len(m.browserStack) != 0 {
		t.Errorf("stack depth = %d, want 0", len(m.browserStack))
	}
	if m.browserSelected != 1 {
		t.Errorf("browserSelected = %d, want 1 (Album entry)", m.browserSelected)
	}
}

func TestBrowserBackAtStartLeavesCueFolder(t *testing.T) {
	cuePath := "/music/Album.cue"
	parentEntries := []library.Entry{
		audioEntry("song.flac", "/music/song.flac"),
		{Kind: library.KindCueDir, Name: "Album.cue/", Path: cuePath, CuePath: cuePath},
	}
	sc := &testScanner{dirs: map[string][]library.Entry{
		"/music": parentEntries,
	}}
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = sc
		opts.Player = newFakePlayer()
		opts.StartDir = cuePath
	})
	m = resize(t, m, 80, 10)
	m.browserContainer = library.KindCueDir
	m.browserEntries = []library.Entry{cueTrackEntry("One", "/music/song.flac", cuePath, 1, 0, 3*time.Minute)}
	m.browserEntriesPath = cuePath

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)

	if m.browserPath != "/music" {
		t.Fatalf("browserPath after back at start = %q, want /music", m.browserPath)
	}
	if m.browserContainer != library.KindDir {
		t.Errorf("browserContainer = %v after leaving the initial CUE folder, want KindDir", m.browserContainer)
	}
	if len(m.browserStack) != 0 {
		t.Errorf("stack depth = %d, want 0", len(m.browserStack))
	}
	if m.browserSelected != 1 {
		t.Errorf("browserSelected = %d, want 1 (CUE folder entry)", m.browserSelected)
	}
}

func TestBrowserBackAtFilesystemRootDoesNothing(t *testing.T) {
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = &testScanner{}
		opts.Player = newFakePlayer()
		opts.StartDir = "/"
	})
	m = resize(t, m, 80, 10)

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyBackspace))

	if cmd != nil {
		t.Errorf("command = %v, want nil at filesystem root", cmd)
	}
	if m.browserPath != "/" {
		t.Errorf("browserPath = %q, want /", m.browserPath)
	}
	if len(m.browserStack) != 0 {
		t.Errorf("stack depth = %d, want 0", len(m.browserStack))
	}
}

func TestBrowserEnterCueFolderAndBack(t *testing.T) {
	cuePath := "/music/Album.cue"
	tracks := []library.Entry{
		cueTrackEntry("One", "/music/song.flac", cuePath, 1, 0, 3*time.Minute),
		cueTrackEntry("Two", "/music/song.flac", cuePath, 2, 3*time.Minute, 2*time.Minute),
	}
	sc := &testScanner{
		dirs: map[string][]library.Entry{
			"/music": {{Kind: library.KindCueDir, Name: "Album.cue/", Path: cuePath, CuePath: cuePath}},
		},
		cues: map[string][]library.Entry{cuePath: tracks},
	}
	m, _ := newBrowserModel(t, sc)
	m.browserEntries = sc.dirs["/music"]

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserContainer != library.KindCueDir {
		t.Errorf("browserContainer = %v after entering a CUE folder, want KindCueDir", m.browserContainer)
	}
	if len(m.browserEntries) != 2 || m.browserEntries[0].Kind != library.KindCueTrack {
		t.Fatalf("CUE entries = %#v, want two tracks", m.browserEntries)
	}

	m, cmd = pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserContainer != library.KindDir {
		t.Errorf("browserContainer = %v after leaving a CUE folder, want KindDir", m.browserContainer)
	}
	if m.browserPath != "/music" || len(m.browserEntries) != 1 {
		t.Errorf("back location = %q with %d entries, want /music with 1", m.browserPath, len(m.browserEntries))
	}
}

func TestBrowserCueRowsShowDurationsAtSmallAndLargeSizes(t *testing.T) {
	cuePath := "/music/Album.cue"
	entries := []library.Entry{
		cueTrackEntry("01. One — Artist", "/music/song.flac", cuePath, 1, 0, 3*time.Minute),
		cueTrackEntry("02. Two — Artist", "/music/song.flac", cuePath, 2, 3*time.Minute, 2*time.Minute),
	}
	for _, size := range []struct {
		width, height int
	}{
		{100, 30},
		{60, 10},
	} {
		m, _ := newBrowserModel(t, &testScanner{})
		m = resize(t, m, size.width, size.height)
		m.browserPath = cuePath
		m.browserContainer = library.KindCueDir
		m.browserEntries = entries

		plain := ansi.Strip(m.View().Content)
		if !strings.Contains(plain, "3:00") || !strings.Contains(plain, "2:00") {
			t.Errorf("%dx%d view lacks CUE durations:\n%s", size.width, size.height, plain)
		}
		for i, line := range strings.Split(m.View().Content, "\n") {
			if got := ansi.StringWidth(line); got != size.width {
				t.Errorf("%dx%d view line %d width = %d", size.width, size.height, i, got)
			}
		}

		// The rows themselves must also exactly fill the browser pane.
		paneWidth := (size.width - 1) / 2
		bodyHeight := size.height - headerRows - footerRows
		for i, line := range m.browserLines(paneWidth, bodyHeight) {
			if got := ansi.StringWidth(line); got != paneWidth {
				t.Errorf("%dx%d browser line %d width = %d, want %d", size.width, size.height, i, got, paneWidth)
			}
		}
	}
}

func TestBrowserTagRowsShowTrackTitleAlbumArtistAndDuration(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserShowTags = true
	entries := []library.Entry{
		audioEntry("track01.mp3", "/music/track01.mp3"),
		audioEntry("track02.mp3", "/music/track02.mp3"),
		audioEntry("track03.mp3", "/music/track03.mp3"),
		audioEntry("track04.mp3", "/music/track04.mp3"),
	}
	m.browserEntries = entries
	m.browserMeta = map[string]meta.Info{
		entries[0].Path: {TrackNo: 1, Title: "Opening", Album: "Record", Artist: "Band", Duration: 3*time.Minute + 45*time.Second},
		entries[1].Path: {TrackNo: 2, Title: "Interlude", Duration: time.Minute + 2*time.Second},
		entries[2].Path: {},
		entries[3].Path: {Artist: "Guest", Duration: 30 * time.Second},
	}

	lines := m.browserLines(44, len(entries)+1)
	wants := []string{
		"  01. Opening — Record — Band" + strings.Repeat(" ", 11) + "3:45",
		"  02. Interlude" + strings.Repeat(" ", 25) + "1:02",
		"  track03.mp3" + strings.Repeat(" ", 26) + "--:--",
		"  track04 — Guest" + strings.Repeat(" ", 23) + "0:30",
	}
	for i, want := range wants {
		got := strings.TrimRight(ansi.Strip(lines[i+1]), " ")
		if got != want {
			t.Errorf("tag row %d = %q, want %q", i, got, want)
		}
	}
}

func TestBrowserTagRowRightAlignsDuration(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserShowTags = true
	entry := audioEntry("track01.mp3", "/music/track01.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserMeta = map[string]meta.Info{
		entry.Path: {TrackNo: 1, Title: "Opening", Duration: 3*time.Minute + 45*time.Second},
	}

	got := strings.TrimRight(ansi.Strip(m.browserLines(40, 2)[1]), " ")
	want := "  01. Opening" + strings.Repeat(" ", 23) + "3:45"
	if got != want {
		t.Errorf("tag row = %q, want %q", got, want)
	}
}

func TestBrowserTagRowShowsDurationPlaceholderBeforeProbe(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserShowTags = true
	m.browserEntries = []library.Entry{audioEntry("track01.mp3", "/music/track01.mp3")}

	got := strings.TrimRight(ansi.Strip(m.browserLines(40, 2)[1]), " ")
	want := "  track01.mp3" + strings.Repeat(" ", 22) + "--:--"
	if got != want {
		t.Errorf("tag row = %q, want %q", got, want)
	}
}

func TestBrowserTagRowsTruncateLabelButKeepDuration(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserShowTags = true
	entry := audioEntry("track01.mp3", "/music/track01.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserMeta = map[string]meta.Info{
		entry.Path: {TrackNo: 1, Title: "A very long title", Album: "A very long album", Artist: "A very long artist", Duration: 3*time.Minute + 45*time.Second},
	}

	line := ansi.Strip(m.browserLines(20, 2)[1])
	if width := ansi.StringWidth(line); width != 20 {
		t.Errorf("tag row width = %d, want 20", width)
	}
	if !strings.HasSuffix(line, " 3:45") {
		t.Errorf("truncated tag row = %q, want right-aligned duration", line)
	}
	if !strings.Contains(line, "…") {
		t.Errorf("truncated tag row = %q, want ellipsis", line)
	}
}

func TestBrowserToggleTagsSwitchesLabelsAndStatusIndicator(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	entry := audioEntry("track01.mp3", "/music/track01.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserMeta = map[string]meta.Info{
		entry.Path: {TrackNo: 1, Title: "Opening", Album: "Record", Artist: "Band", Duration: 3*time.Minute + 45*time.Second},
	}

	if plain := ansi.Strip(m.statusLine()); !strings.Contains(plain, "[FILENAME]") {
		t.Fatalf("default status line = %q, want [FILENAME]", plain)
	}
	if row := strings.TrimRight(ansi.Strip(m.browserLines(40, 2)[1]), " "); row != "  track01.mp3" {
		t.Fatalf("default row = %q, want filename", row)
	}

	m, _ = pressForCmd(t, m, runeKey('t'))
	if !m.browserShowTags {
		t.Fatal("browserShowTags = false after t")
	}
	if plain := ansi.Strip(m.statusLine()); !strings.Contains(plain, "[TAG]") {
		t.Errorf("tag status line = %q, want [TAG]", plain)
	}
	if row := strings.TrimRight(ansi.Strip(m.browserLines(40, 2)[1]), " "); row != "  01. Opening — Record — Band"+strings.Repeat(" ", 7)+"3:45" {
		t.Errorf("tag row = %q, want tags with duration", row)
	}

	m, _ = pressForCmd(t, m, runeKey('t'))
	if m.browserShowTags {
		t.Fatal("browserShowTags = true after second t")
	}
	if plain := ansi.Strip(m.statusLine()); !strings.Contains(plain, "[FILENAME]") {
		t.Errorf("restored status line = %q, want [FILENAME]", plain)
	}
	if row := strings.TrimRight(ansi.Strip(m.browserLines(40, 2)[1]), " "); row != "  track01.mp3" {
		t.Errorf("restored row = %q, want filename", row)
	}
}

func TestBrowserToggleTagsProbesPlainAudioOnly(t *testing.T) {
	prober := &fakeProber{info: map[string]meta.Info{
		"/music/a.mp3": {TrackNo: 4, Title: "Tagged", Album: "Record", Artist: "Band", Duration: time.Minute + 23*time.Second},
	}}
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = &testScanner{}
		opts.Prober = prober
		opts.StartDir = "/music"
	})
	m = resize(t, m, 100, 30)
	m.browserEntries = []library.Entry{
		audioEntry("a.mp3", "/music/a.mp3"),
		{Kind: library.KindDir, Name: "Sub", Path: "/music/Sub"},
		{Kind: library.KindPlaylist, Name: "list.m3u/", Path: "/music/list.m3u"},
		cueTrackEntry("One", "/music/album.flac", "/music/Album.cue", 1, 0, time.Minute),
		{Kind: library.KindInvalidCue, Name: "Bad.cue", Path: "/music/Bad.cue", Err: errors.New("bad")},
	}

	m, cmd := pressForCmd(t, m, runeKey('t'))
	m = applyBrowserCmd(t, m, cmd)

	if got := prober.callCount(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
	if got := prober.calls[0]; got != "/music/a.mp3" {
		t.Errorf("probed %q, want /music/a.mp3", got)
	}
	if row := strings.TrimRight(ansi.Strip(m.browserLines(40, 2)[1]), " "); row != "  04. Tagged — Record — Band"+strings.Repeat(" ", 8)+"1:23" {
		t.Errorf("tag row after probe = %q", row)
	}
}

func TestBrowserLoadProbesTagsOnlyWhenEnabled(t *testing.T) {
	prober := &fakeProber{}
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = &testScanner{}
		opts.Prober = prober
		opts.StartDir = "/music"
	})
	m = resize(t, m, 100, 30)
	entries := []library.Entry{audioEntry("a.mp3", "/music/a.mp3")}

	next, cmd := m.Update(browserLoadedMsg{gen: m.browserGen, path: "/music", entries: entries})
	m = next.(*Model)
	if cmd != nil {
		t.Fatalf("filename-mode load returned command %T, want nil", cmd)
	}
	if got := prober.callCount(); got != 0 {
		t.Fatalf("probe calls in filename mode = %d, want 0", got)
	}

	m.browserShowTags = true
	next, cmd = m.Update(browserLoadedMsg{gen: m.browserGen, path: "/music", entries: entries})
	m = next.(*Model)
	if cmd == nil {
		t.Fatal("tag-mode load returned no probe command")
	}
	m = applyBrowserCmd(t, m, cmd)
	if got := prober.callCount(); got != 1 {
		t.Errorf("probe calls in tag mode = %d, want 1", got)
	}
}

func TestBrowserTagProbeDeduplicatesWhileInFlight(t *testing.T) {
	prober := &fakeProber{}
	m := newTestModel(t, func(opts *Options) {
		opts.Scanner = &testScanner{}
		opts.Prober = prober
		opts.StartDir = "/music"
	})
	m.browserEntries = []library.Entry{audioEntry("a.mp3", "/music/a.mp3")}

	m, cmd := pressForCmd(t, m, runeKey('t'))
	if cmd == nil {
		t.Fatal("first tag toggle returned no probe command")
	}
	m, _ = pressForCmd(t, m, runeKey('t'))
	m, again := pressForCmd(t, m, runeKey('t'))
	if again != nil {
		t.Fatalf("re-enabled tag mode scheduled a duplicate probe: %T", again)
	}
	m = applyBrowserCmd(t, m, cmd)
	if got := prober.callCount(); got != 1 {
		t.Errorf("probe calls = %d, want 1", got)
	}
}

func TestBrowserIgnoresStaleTagProbeResults(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	entry := audioEntry("a.mp3", "/music/a.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserShowTags = true
	m.browserGen = 3

	next, _ := m.Update(browserMetadataMsg{
		gen:  2,
		path: entry.Path,
		info: meta.Info{TrackNo: 1, Title: "Stale", Album: "Old", Artist: "Band"},
	})
	m = next.(*Model)
	if row := strings.TrimRight(ansi.Strip(m.browserLines(20, 2)[1]), " "); row != "  a.mp3"+strings.Repeat(" ", 8)+"--:--" {
		t.Errorf("stale probe changed row to %q", row)
	}
}

func TestBrowserEnterInvalidCueShowsErrorAndDoesNotPlay(t *testing.T) {
	sc := &testScanner{}
	m, fp := newBrowserModel(t, sc)
	m.queue.Append(
		playlistItem("Queued", "Artist", 1, time.Minute),
		playlistItem("Next", "Artist", 2, time.Minute),
	)
	m.queue.SetCurrent(0)
	before := m.queue.Snapshot()
	store := m.store.(*fakeStore)
	m.browserEntries = []library.Entry{{
		Kind: library.KindInvalidCue,
		Name: "Broken.cue",
		Path: "/music/Broken.cue",
		Err:  errors.New("corrupt cue sheet"),
	}}

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	if cmd != nil {
		t.Fatalf("Enter on invalid CUE returned command %T, want nil", cmd)
	}
	if !m.statusIsError {
		t.Error("statusIsError = false, want true")
	}
	if !strings.Contains(m.statusMsg, "corrupt cue sheet") {
		t.Errorf("statusMsg = %q, want the CUE error", m.statusMsg)
	}
	if len(fp.played) != 0 {
		t.Errorf("player played %d items, want none", len(fp.played))
	}
	if after := m.queue.Snapshot(); !snapshotsEqual(before, after) {
		t.Errorf("invalid CUE changed the queue:\n before %+v\n after  %+v", before, after)
	}
	if got := store.saveCount(); got != 0 {
		t.Errorf("queue saves = %d, want 0", got)
	}
}

func TestBrowserEnterAudioPreviewsWithoutChangingQueue(t *testing.T) {
	m, fp := newBrowserModel(t, &testScanner{})
	m.queue.Append(
		playlistItem("Queued", "Artist", 1, time.Minute),
		playlistItem("Next", "Artist", 2, time.Minute),
	)
	m.queue.SetCurrent(0)
	before := m.queue.Snapshot()
	store := m.store.(*fakeStore)
	m.browserEntries = []library.Entry{
		audioEntry("first.flac", "/music/first.flac"),
		audioEntry("second.flac", "/music/second.flac"),
	}
	m.browserSelected = 1

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	if after := m.queue.Snapshot(); !snapshotsEqual(before, after) {
		t.Errorf("Enter changed the queue:\n before %+v\n after  %+v", before, after)
	}
	if got := store.saveCount(); got != 0 {
		t.Errorf("queue saves = %d, want 0", got)
	}
	if len(fp.played) != 1 {
		t.Fatalf("Play calls = %d, want 1", len(fp.played))
	}
	if got := fp.played[0].Path; got != "/music/second.flac" {
		t.Errorf("played path = %q, want /music/second.flac", got)
	}
	if !m.previewActive {
		t.Error("previewActive = false, want true")
	}
	if !strings.Contains(m.statusMsg, "previewing") {
		t.Errorf("statusMsg = %q, want previewing", m.statusMsg)
	}
}

func TestBrowserEnterCueTrackPreviewsCueTrack(t *testing.T) {
	cuePath := "/music/Album.cue"
	tracks := []library.Entry{
		cueTrackEntry("One", "/music/song.flac", cuePath, 1, 0, time.Minute),
		cueTrackEntry("Two", "/music/song.flac", cuePath, 2, time.Minute, 90*time.Second),
		cueTrackEntry("Three", "/music/song.flac", cuePath, 3, 2*time.Minute, time.Minute),
	}
	sc := &testScanner{cues: map[string][]library.Entry{cuePath: tracks}}
	m, fp := newBrowserModel(t, sc)
	m.queue.Append(playlistItem("Queued", "Artist", 1, time.Minute))
	m.queue.SetCurrent(0)
	before := m.queue.Snapshot()
	store := m.store.(*fakeStore)
	m.browserPath = cuePath
	m.browserContainer = library.KindCueDir
	m.browserEntries = tracks
	m.browserSelected = 1

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	if len(fp.played) != 1 {
		t.Fatalf("Play calls = %d, want 1", len(fp.played))
	}
	got := fp.played[0]
	if got.CueTrack != 2 {
		t.Errorf("played CUE track = %d, want 2", got.CueTrack)
	}
	if got.CuePath != cuePath {
		t.Errorf("played cue path = %q, want %q", got.CuePath, cuePath)
	}
	if got.Start != time.Minute || got.Duration != 90*time.Second {
		t.Errorf("played range = %v+%v, want 1m+90s", got.Start, got.Duration)
	}
	if after := m.queue.Snapshot(); !snapshotsEqual(before, after) {
		t.Errorf("CUE preview changed the queue:\n before %+v\n after  %+v", before, after)
	}
	if got := store.saveCount(); got != 0 {
		t.Errorf("queue saves = %d, want 0", got)
	}
}

func TestBrowserAddSelection(t *testing.T) {
	t.Run("directory walks recursively", func(t *testing.T) {
		sc := &testScanner{walks: map[string][]library.Entry{
			"/music/Album": {
				audioEntry("one.flac", "/music/Album/one.flac"),
				audioEntry("two.flac", "/music/Album/two.flac"),
			},
		}}
		m, _ := newBrowserModel(t, sc)
		m.browserEntries = []library.Entry{{Kind: library.KindDir, Name: "Album", Path: "/music/Album"}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		if sc.walkCalls != 1 {
			t.Errorf("Walk calls = %d, want 1", sc.walkCalls)
		}
		if got := len(m.queue.Snapshot().Items); got != 2 {
			t.Errorf("queue length = %d, want 2", got)
		}
	})

	t.Run("cue folder expands tracks", func(t *testing.T) {
		cuePath := "/music/Album.cue"
		sc := &testScanner{cues: map[string][]library.Entry{
			cuePath: {
				cueTrackEntry("One", "/music/song.flac", cuePath, 1, 0, time.Minute),
				cueTrackEntry("Two", "/music/song.flac", cuePath, 2, time.Minute, time.Minute),
			},
		}}
		m, _ := newBrowserModel(t, sc)
		m.browserEntries = []library.Entry{{Kind: library.KindCueDir, Name: "Album.cue/", Path: cuePath, CuePath: cuePath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		if got := len(m.queue.Snapshot().Items); got != 2 {
			t.Errorf("queue length = %d, want 2", got)
		}
	})

	t.Run("playlist expands items", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "one.flac", "")
		playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\n#EXTINF:60,Artist - Song\none.flac\n")
		m, _ := newBrowserModel(t, &testScanner{})
		m.browserEntries = []library.Entry{{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		items := m.queue.Snapshot().Items
		if len(items) != 1 {
			t.Fatalf("queue length = %d, want 1", len(items))
		}
		if items[0].Title != "Song" || items[0].Artist != "Artist" {
			t.Errorf("playlist item = %#v, want Song by Artist", items[0])
		}
	})

	t.Run("add all appends current location", func(t *testing.T) {
		sc := &testScanner{walks: map[string][]library.Entry{
			"/music": {
				audioEntry("one.flac", "/music/one.flac"),
				audioEntry("two.flac", "/music/two.flac"),
			},
		}}
		m, _ := newBrowserModel(t, sc)
		m.queue.Append(queue.Item{Title: "existing"})
		m.browserEntries = []library.Entry{audioEntry("one.flac", "/music/one.flac")}

		m, cmd := pressForCmd(t, m, runeKey('A'))
		m = applyBrowserCmd(t, m, cmd)
		snapshot := m.queue.Snapshot()
		if len(snapshot.Items) != 3 {
			t.Fatalf("queue length = %d, want 3", len(snapshot.Items))
		}
		if snapshot.Items[0].Title != "existing" {
			t.Errorf("first item = %q, want existing", snapshot.Items[0].Title)
		}
	})
}

func TestBrowserFilterSearchMode(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m = resize(t, m, 80, 10)
	m.browserEntries = []library.Entry{
		audioEntry("Alpha.flac", "/music/Alpha.flac"),
		audioEntry("Alpine.flac", "/music/Alpine.flac"),
		audioEntry("Beta.flac", "/music/Beta.flac"),
		audioEntry("Gamma.flac", "/music/Gamma.flac"),
	}

	m, _ = pressForCmd(t, m, runeKey('/'))
	if !m.browserSearching {
		t.Fatal("browserSearching = false after /")
	}
	for _, r := range "ALP" {
		m, _ = pressForCmd(t, m, runeKey(r))
	}
	if m.browserFilter != "ALP" {
		t.Fatalf("filter = %q, want ALP", m.browserFilter)
	}
	if got := len(m.browserVisibleEntries()); got != 2 {
		t.Fatalf("visible entries = %d, want 2", got)
	}

	m, _ = pressForCmd(t, m, specialKey(tea.KeyDown))
	if m.browserSelected != 1 {
		t.Errorf("selected after down = %d, want 1", m.browserSelected)
	}
	m, _ = pressForCmd(t, m, specialKey(tea.KeyUp))
	if m.browserSelected != 0 {
		t.Errorf("selected after up = %d, want 0", m.browserSelected)
	}

	m, _ = pressForCmd(t, m, specialKey(tea.KeyEnter))
	if m.browserSearching {
		t.Error("search mode still active after Enter")
	}
	if m.browserFilter != "ALP" {
		t.Errorf("filter after Enter = %q, want ALP", m.browserFilter)
	}

	m, _ = pressForCmd(t, m, runeKey('/'))
	m, _ = pressForCmd(t, m, specialKey(tea.KeyBackspace))
	for range 2 {
		m, _ = pressForCmd(t, m, runeKey('z'))
	}
	if got := len(m.browserVisibleEntries()); got != 0 {
		t.Errorf("visible entries for no-match query = %d, want 0", got)
	}
	if plain := ansi.Strip(m.View().Content); !strings.Contains(plain, "No matches") {
		t.Errorf("no-match view lacks empty state:\n%s", plain)
	}

	m, _ = pressForCmd(t, m, specialKey(tea.KeyEscape))
	if m.browserSearching || m.browserFilter != "" {
		t.Errorf("Esc left search active=%v filter=%q", m.browserSearching, m.browserFilter)
	}
	if got := len(m.browserVisibleEntries()); got != 4 {
		t.Errorf("visible entries after Esc = %d, want 4", got)
	}
}

func TestBrowserFilterMatchesNamesNotParentPaths(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserEntries = []library.Entry{
		audioEntry("Alpha.flac", "/home/alex/Music/Alpha.flac"),
		audioEntry("Beta.flac", "/home/alex/Music/Beta.flac"),
	}

	m.browserFilter = "home"
	if got := len(m.browserVisibleEntries()); got != 0 {
		t.Errorf("visible entries for parent-path query = %d, want 0", got)
	}

	m.browserFilter = "alpha"
	if got := len(m.browserVisibleEntries()); got != 1 {
		t.Errorf("visible entries for name query = %d, want 1", got)
	}
}

func TestBrowserFilterMatchesTagsInTagMode(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	amber := audioEntry("a.mp3", "/music/a.mp3")
	blue := audioEntry("b.mp3", "/music/b.mp3")
	m.browserEntries = []library.Entry{amber, blue}
	m.browserMeta = map[string]meta.Info{
		amber.Path: {Title: "Amber", Album: "Record", Artist: "Band"},
		blue.Path:  {Title: "Blue", Album: "Record", Artist: "Band"},
	}

	m.browserFilter = "amber"
	if got := len(m.browserVisibleEntries()); got != 0 {
		t.Fatalf("filename-mode matches for amber = %d, want 0", got)
	}

	m.browserShowTags = true
	visible := m.browserVisibleEntries()
	if len(visible) != 1 || visible[0].Path != amber.Path {
		t.Fatalf("tag-mode matches for amber = %#v, want a.mp3", visible)
	}

	m.browserFilter = "b.mp3"
	visible = m.browserVisibleEntries()
	if len(visible) != 1 || visible[0].Path != blue.Path {
		t.Errorf("tag-mode filename matches = %#v, want b.mp3", visible)
	}
}

func TestBrowserLoadErrorAndStaleGeneration(t *testing.T) {
	sc := &testScanner{dirErr: map[string]error{"/music/Bad": errors.New("permission denied")}}
	m, _ := newBrowserModel(t, sc)
	m.browserEntries = []library.Entry{{Kind: library.KindDir, Name: "Bad", Path: "/music/Bad"}}

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)
	if !m.statusIsError {
		t.Error("statusIsError = false, want true after load error")
	}
	if !strings.Contains(m.statusMsg, "permission denied") {
		t.Errorf("statusMsg = %q, want load error", m.statusMsg)
	}
	if m.browserLoading {
		t.Error("browserLoading = true after failed load")
	}
	_ = m.View()

	before := m.browserEntries
	next, _ := m.Update(browserLoadedMsg{
		gen:     m.browserGen - 1,
		path:    m.browserPath,
		entries: []library.Entry{audioEntry("stale.flac", "/music/stale.flac")},
	})
	updated := next.(*Model)
	if len(updated.browserEntries) != len(before) || (len(before) > 0 && updated.browserEntries[0].Name != before[0].Name) {
		t.Errorf("stale generation replaced entries with %#v", updated.browserEntries)
	}
}

func TestBrowserPlaylistCueResolutionAndMissingFiles(t *testing.T) {
	t.Run("resolves cue track", func(t *testing.T) {
		dir := t.TempDir()
		audio := writeTestFile(t, dir, "song.flac", "")
		cuePath := writeTestFile(t, dir, "Album.cue", testCueSheet)
		playlistPath := writeTestFile(t, dir, "list.m3u",
			"#EXTM3U\n#EXTINF:180,Artist - One\n#EXT-X-PLAYER2-CUE:cue=Album.cue;track=1\nsong.flac\n")
		sc := &testScanner{resolve: func(cue string, track int) (library.Entry, error) {
			if cue != cuePath || track != 1 {
				return library.Entry{}, fmt.Errorf("unexpected resolve %q %d", cue, track)
			}
			return library.Entry{
				Kind: library.KindCueTrack, Path: audio, CuePath: cuePath, TrackNo: 1,
				Start: 10 * time.Second, Duration: 2 * time.Minute,
				Meta: meta.Info{Title: "One", Artist: "Artist", Album: "Resolved Album", TrackNo: 1},
			}, nil
		}}
		m, _ := newBrowserModel(t, sc)
		m.browserEntries = []library.Entry{{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		items := m.queue.Snapshot().Items
		if len(items) != 1 {
			t.Fatalf("queue length = %d, want 1", len(items))
		}
		item := items[0]
		if item.Path != audio || item.CuePath != cuePath || item.CueTrack != 1 {
			t.Errorf("resolved item = %#v", item)
		}
		if item.Start != 10*time.Second {
			t.Errorf("start = %v, want 10s", item.Start)
		}
		if item.Duration != 2*time.Minute {
			t.Errorf("duration = %v, want the CUE sheet duration 2m", item.Duration)
		}
		if item.Album != "Resolved Album" || item.Title != "One" {
			t.Errorf("metadata = %#v, want resolved album and playlist title", item)
		}
	})

	t.Run("mismatched EXTINF duration uses the CUE sheet", func(t *testing.T) {
		dir := t.TempDir()
		audio := writeTestFile(t, dir, "song.flac", "")
		cuePath := writeTestFile(t, dir, "Album.cue", testCueSheet)
		playlistPath := writeTestFile(t, dir, "list.m3u",
			"#EXTM3U\n#EXTINF:999,Artist - One\n#EXT-X-PLAYER2-CUE:cue=Album.cue;track=1\nsong.flac\n")
		sc := &testScanner{resolve: func(string, int) (library.Entry, error) {
			return library.Entry{
				Kind: library.KindCueTrack, Path: audio, CuePath: cuePath, TrackNo: 1,
				Start: 10 * time.Second, Duration: 45 * time.Second,
			}, nil
		}}
		m, _ := newBrowserModel(t, sc)
		m.browserEntries = []library.Entry{{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		items := m.queue.Snapshot().Items
		if len(items) != 1 {
			t.Fatalf("queue length = %d, want 1", len(items))
		}
		if got := items[0].Duration; got != 45*time.Second {
			t.Errorf("duration = %v, want the sheet duration 45s", got)
		}
	})

	t.Run("falls back to whole file when resolution fails", func(t *testing.T) {
		dir := t.TempDir()
		audio := writeTestFile(t, dir, "song.flac", "")
		writeTestFile(t, dir, "Album.cue", testCueSheet)
		playlistPath := writeTestFile(t, dir, "list.m3u",
			"#EXTM3U\n#EXTINF:180,Artist - One\n#EXT-X-PLAYER2-CUE:cue=Album.cue;track=1\nsong.flac\n")
		sc := &testScanner{resolve: func(string, int) (library.Entry, error) {
			return library.Entry{}, errors.New("track vanished")
		}}
		m, _ := newBrowserModel(t, sc)
		m.browserEntries = []library.Entry{{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		items := m.queue.Snapshot().Items
		if len(items) != 1 {
			t.Fatalf("queue length = %d, want 1", len(items))
		}
		item := items[0]
		if item.Path != audio || item.CuePath != "" || item.CueTrack != 0 || item.Start != 0 {
			t.Errorf("fallback item = %#v, want whole-file entry", item)
		}
	})

	t.Run("skips missing files with a count", func(t *testing.T) {
		dir := t.TempDir()
		present := writeTestFile(t, dir, "present.flac", "")
		playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\nmissing.flac\npresent.flac\n")
		m, _ := newBrowserModel(t, &testScanner{})
		m.browserEntries = []library.Entry{{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		items := m.queue.Snapshot().Items
		if len(items) != 1 || items[0].Path != present {
			t.Fatalf("items = %#v, want only present.flac", items)
		}
		if !strings.Contains(m.statusMsg, "skipped 1") {
			t.Errorf("statusMsg = %q, want a skipped count", m.statusMsg)
		}
	})

	t.Run("skips directories with audio extensions", func(t *testing.T) {
		dir := t.TempDir()
		present := writeTestFile(t, dir, "present.flac", "")
		if err := os.Mkdir(filepath.Join(dir, "folder.flac"), 0o755); err != nil {
			t.Fatal(err)
		}
		playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\nfolder.flac\npresent.flac\n")
		m, _ := newBrowserModel(t, &testScanner{})
		m.browserEntries = []library.Entry{{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}}

		m, cmd := pressForCmd(t, m, runeKey('a'))
		m = applyBrowserCmd(t, m, cmd)
		items := m.queue.Snapshot().Items
		if len(items) != 1 || items[0].Path != present {
			t.Fatalf("items = %#v, want only the regular file", items)
		}
		if !strings.Contains(m.statusMsg, "skipped 1") {
			t.Errorf("statusMsg = %q, want the directory counted as skipped", m.statusMsg)
		}
	})
}

func TestBrowserPlaylistFolderNavigation(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "one.flac", "")
	playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\n#EXTINF:60,Artist - One\none.flac\n")
	sc := &testScanner{dirs: map[string][]library.Entry{
		dir: {
			audioEntry("intro.flac", filepath.Join(dir, "intro.flac")),
			{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath},
		},
	}}
	m, _ := newBrowserModel(t, sc)
	m.browserPath = dir
	m.browserEntriesPath = dir
	m.browserEntries = sc.dirs[dir]
	m.browserSelected = 1
	queueBefore := m.queue.Snapshot()

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	if m.browserContainer != library.KindPlaylist {
		t.Errorf("browserContainer = %v, want KindPlaylist", m.browserContainer)
	}
	if m.browserPath != playlistPath {
		t.Errorf("browserPath = %q, want %q", m.browserPath, playlistPath)
	}
	if len(m.browserEntries) != 1 {
		t.Fatalf("browser entries = %#v, want one playlist item", m.browserEntries)
	}
	if m.browserEntries[0].Kind != library.KindAudio {
		t.Errorf("entry kind = %v, want KindAudio", m.browserEntries[0].Kind)
	}
	if m.browserEntries[0].Name != "One — Artist" {
		t.Errorf("entry name = %q, want %q", m.browserEntries[0].Name, "One — Artist")
	}
	if !snapshotsEqual(queueBefore, m.queue.Snapshot()) {
		t.Error("entering a playlist folder changed the real queue")
	}
	if got := m.store.(*fakeStore).saveCount(); got != 0 {
		t.Errorf("queue saves = %d, want 0 for playlist navigation", got)
	}

	m, cmd = pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)

	if m.browserContainer != library.KindDir {
		t.Errorf("browserContainer after back = %v, want KindDir", m.browserContainer)
	}
	if m.browserPath != dir {
		t.Errorf("browserPath after back = %q, want %q", m.browserPath, dir)
	}
	if len(m.browserEntries) != 2 || m.browserEntries[1].Kind != library.KindPlaylist {
		t.Fatalf("parent entries = %#v, want the playlist row", m.browserEntries)
	}
	if m.browserSelected != 1 {
		t.Errorf("browserSelected after back = %d, want 1 (playlist row)", m.browserSelected)
	}
}

func TestBrowserPlaylistFolderPreviewStartsFolderEntry(t *testing.T) {
	dir := t.TempDir()
	one := writeTestFile(t, dir, "one.flac", "")
	playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\n#EXTINF:60,Artist - One\none.flac\n")
	sc := &testScanner{dirs: map[string][]library.Entry{
		"/music": {
			{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath},
		},
	}}
	m, fp := newBrowserModel(t, sc)
	m.browserPath = "/music"
	m.browserEntriesPath = "/music"
	m.browserEntries = sc.dirs["/music"]
	m.browserSelected = 0

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)
	if len(m.browserEntries) != 1 {
		t.Fatalf("playlist entries = %#v, want one row", m.browserEntries)
	}

	queueBefore := m.queue.Snapshot()
	m, cmd = pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	if got := len(fp.played); got != 1 {
		t.Fatalf("Play calls = %d, want 1", got)
	}
	if got := fp.played[0].Path; got != one {
		t.Errorf("played path = %q, want %q", got, one)
	}
	if !m.previewActive {
		t.Error("previewActive = false, want preview active for the folder entry")
	}
	if !m.previewingEntry(m.browserEntries[0]) {
		t.Errorf("entry %#v is not marked as previewing", m.browserEntries[0])
	}
	if after := m.queue.Snapshot(); !snapshotsEqual(queueBefore, after) {
		t.Errorf("queue changed after folder preview:\n before %+v\n after  %+v", queueBefore, after)
	}
	if got := m.store.(*fakeStore).saveCount(); got != 0 {
		t.Errorf("queue saves = %d, want 0 for folder preview", got)
	}
}

func TestBrowserPlaylistFolderStateSurvivesRescanAndBookmarks(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "one.flac", "")
	playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\none.flac\n")
	sc := &testScanner{dirs: map[string][]library.Entry{
		dir: {{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath}},
	}}
	m, _ := newBrowserModel(t, sc)
	m.browserPath = dir
	m.browserEntriesPath = dir
	m.browserEntries = sc.dirs[dir]

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	m, cmd = pressForCmd(t, m, runeKey('R'))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserContainer != library.KindPlaylist {
		t.Errorf("browserContainer after rescan = %v, want KindPlaylist", m.browserContainer)
	}
	if m.browserPath != playlistPath || m.browserEntriesPath != playlistPath {
		t.Errorf("rescan location = %q/%q, want %q", m.browserPath, m.browserEntriesPath, playlistPath)
	}
	if len(m.browserEntries) != 1 || m.browserEntries[0].Kind != library.KindAudio {
		t.Fatalf("rescan entries = %#v, want one audio item", m.browserEntries)
	}

	m, _ = pressForCmd(t, m, runeKey('F'))
	if !m.browserBookmarks {
		t.Fatal("bookmark view did not open")
	}
	m, cmd = pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)

	if m.browserContainer != library.KindPlaylist {
		t.Errorf("browserContainer after bookmarks = %v, want KindPlaylist", m.browserContainer)
	}
	if m.browserPath != playlistPath {
		t.Errorf("browserPath after bookmarks = %q, want %q", m.browserPath, playlistPath)
	}
	if len(m.browserEntries) != 1 || m.browserEntries[0].Kind != library.KindAudio {
		t.Fatalf("entries after bookmarks = %#v, want one audio item", m.browserEntries)
	}
}

func TestBrowserPlaylistFolderSkipsMissingEntries(t *testing.T) {
	dir := t.TempDir()
	present := writeTestFile(t, dir, "present.flac", "")
	playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\nmissing.flac\npresent.flac\n")
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserEntries = []library.Entry{
		{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath},
	}

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	if len(m.browserEntries) != 1 || m.browserEntries[0].Path != present {
		t.Fatalf("entries = %#v, want only present.flac", m.browserEntries)
	}
	if !strings.Contains(m.statusMsg, "skipped 1") {
		t.Errorf("statusMsg = %q, want a skipped count", m.statusMsg)
	}
}

func TestBrowserPlaylistFolderResolvesCueTrack(t *testing.T) {
	dir := t.TempDir()
	audio := writeTestFile(t, dir, "song.flac", "")
	cuePath := writeTestFile(t, dir, "Album.cue", testCueSheet)
	playlistPath := writeTestFile(t, dir, "list.m3u",
		"#EXTM3U\n#EXTINF:180,Artist - One\n#EXT-X-PLAYER2-CUE:cue=Album.cue;track=1\nsong.flac\n")
	sc := &testScanner{resolve: func(cue string, track int) (library.Entry, error) {
		if cue != cuePath || track != 1 {
			return library.Entry{}, fmt.Errorf("unexpected resolve %q %d", cue, track)
		}
		return library.Entry{
			Kind: library.KindCueTrack, Path: audio, CuePath: cuePath, TrackNo: 1,
			Start: 10 * time.Second, Duration: 2 * time.Minute,
			Meta: meta.Info{Title: "One", Artist: "Artist", Album: "Resolved Album", TrackNo: 1},
		}, nil
	}}
	m, _ := newBrowserModel(t, sc)
	m.browserEntries = []library.Entry{
		{Kind: library.KindPlaylist, Name: "list.m3u/", Path: playlistPath},
	}

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)

	if len(m.browserEntries) != 1 {
		t.Fatalf("entries = %#v, want one resolved CUE track", m.browserEntries)
	}
	entry := m.browserEntries[0]
	if entry.Kind != library.KindCueTrack {
		t.Errorf("kind = %v, want KindCueTrack", entry.Kind)
	}
	if entry.Path != audio || entry.CuePath != cuePath || entry.TrackNo != 1 {
		t.Errorf("CUE location = %#v", entry)
	}
	if entry.Start != 10*time.Second || entry.Duration != 2*time.Minute {
		t.Errorf("CUE timing = start %v duration %v", entry.Start, entry.Duration)
	}
	if entry.Meta.Title != "One" || entry.Meta.Artist != "Artist" {
		t.Errorf("CUE metadata = %#v", entry.Meta)
	}
	if entry.Name != "01. One — Artist" {
		t.Errorf("entry name = %q, want %q", entry.Name, "01. One — Artist")
	}
}

func TestBrowserAddAllInsidePlaylistFolder(t *testing.T) {
	dir := t.TempDir()
	one := writeTestFile(t, dir, "one.flac", "")
	playlistPath := writeTestFile(t, dir, "list.m3u", "#EXTM3U\none.flac\n")
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserContainer = library.KindPlaylist
	m.browserPath = playlistPath

	m, cmd := pressForCmd(t, m, runeKey('A'))
	m = applyBrowserCmd(t, m, cmd)

	items := m.queue.Snapshot().Items
	if len(items) != 1 || items[0].Path != one {
		t.Fatalf("queue items = %#v, want the playlist contents", items)
	}
}

func TestQueueItemFromEntryMetadata(t *testing.T) {
	cue := library.Entry{
		Kind:     library.KindCueTrack,
		Name:     "03. Three — Artist",
		Path:     "/music/song.flac",
		CuePath:  "/music/Album.cue",
		TrackNo:  3,
		Start:    30 * time.Second,
		Duration: 2 * time.Minute,
		Meta: meta.Info{
			Title: "Three", Artist: "Artist", Album: "Album", TrackNo: 3,
		},
	}
	item := queueItemFromEntry(cue)
	if item.Path != cue.Path || item.CuePath != cue.CuePath || item.CueTrack != 3 {
		t.Errorf("CUE location = %#v", item)
	}
	if item.Start != 30*time.Second || item.Duration != 2*time.Minute {
		t.Errorf("CUE timing = %#v", item)
	}
	if item.Title != "Three" || item.Artist != "Artist" || item.Album != "Album" || item.TrackNo != 3 {
		t.Errorf("CUE metadata = %#v", item)
	}

	plain := queueItemFromEntry(library.Entry{Kind: library.KindAudio, Path: "/music/song.flac", Duration: 5 * time.Second})
	if plain.Title != "song" {
		t.Errorf("plain filename fallback = %q, want song", plain.Title)
	}
	if plain.Duration != 5*time.Second {
		t.Errorf("plain duration = %v, want 5s", plain.Duration)
	}

	titled := queueItemFromEntry(library.Entry{
		Kind: library.KindAudio,
		Path: "/music/song.flac",
		Meta: meta.Info{Title: "A Title", Artist: "Artist", Album: "Album", TrackNo: 4},
	})
	if titled.Title != "A Title" || titled.Artist != "Artist" || titled.Album != "Album" || titled.TrackNo != 4 {
		t.Errorf("plain metadata = %#v", titled)
	}
}

func TestBrowserBreadcrumbIsHomeAbbreviatedAndWidthSafe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, _ := newBrowserModel(t, &testScanner{})
	m = resize(t, m, 60, 10)

	m.browserPath = filepath.Join(home, "Music", "Album.cue")
	m.browserContainer = library.KindCueDir
	if plain := ansi.Strip(m.View().Content); !strings.Contains(plain, "Files: ~/Music/Album.cue") {
		t.Errorf("breadcrumb lacks home abbreviation: %q", plain)
	}

	m.browserPath = filepath.Join(home, "Music", strings.Repeat("VeryLongArtistName", 4), "Album.cue")
	content := m.View().Content
	lines := strings.Split(content, "\n")
	if len(lines) != 10 {
		t.Fatalf("line count = %d, want 10", len(lines))
	}
	for i, line := range lines {
		if got := ansi.StringWidth(line); got != 60 {
			t.Errorf("line %d width = %d, want 60", i, got)
		}
	}
	title := ""
	for _, line := range lines {
		if strings.Contains(ansi.Strip(line), "Files:") {
			title = ansi.Strip(line)
			break
		}
	}
	if !strings.Contains(title, "Files:") {
		t.Errorf("title = %q, want Files breadcrumb", title)
	}
	if !strings.Contains(title, "…") {
		t.Errorf("long breadcrumb = %q, want left truncation", title)
	}
}

func TestBrowserEmptyDirectoryAndRescanPreservesSelection(t *testing.T) {
	sc := &testScanner{dirs: map[string][]library.Entry{"/music/empty": nil}}
	m, _ := newBrowserModel(t, sc)
	m = resize(t, m, 80, 24)
	m.browserPath = "/music/empty"
	m.browserEntries = nil
	if plain := ansi.Strip(m.View().Content); !strings.Contains(plain, "Empty") {
		t.Errorf("empty directory view lacks empty state:\n%s", plain)
	}

	// Rescan preserves the selected entry even when its index moves.
	sc.dirs["/music"] = []library.Entry{
		audioEntry("a.flac", "/music/a.flac"),
		audioEntry("b.flac", "/music/b.flac"),
	}
	m.browserPath = "/music"
	m.browserEntries = []library.Entry{audioEntry("b.flac", "/music/b.flac")}
	m.browserSelected = 0
	m.browserOffset = 0

	m, cmd := pressForCmd(t, m, runeKey('R'))
	m = applyBrowserCmd(t, m, cmd)
	if len(m.browserEntries) != 2 {
		t.Fatalf("rescan entries = %d, want 2", len(m.browserEntries))
	}
	if m.browserSelected != 1 {
		t.Errorf("selected after rescan = %d, want 1 (b.flac)", m.browserSelected)
	}
}

func TestBrowserActionsIgnoredWhileLoading(t *testing.T) {
	sc := &testScanner{dirs: map[string][]library.Entry{
		"/music/Other": {audioEntry("other.flac", "/music/Other/other.flac")},
	}}
	m, fp := newBrowserModel(t, sc)
	m.browserEntries = []library.Entry{
		{Kind: library.KindDir, Name: "Stale", Path: "/music/Stale"},
		audioEntry("stale.flac", "/music/stale.flac"),
	}
	m.browserEntriesPath = "/music"

	// Starting a load for a new path clears the old listing immediately.
	loadCmd := m.loadBrowser("/music/Other", library.KindDir, 0, 0, "")
	if loadCmd == nil {
		t.Fatal("loadBrowser returned no command")
	}
	if !m.browserLoading {
		t.Error("browserLoading = false after starting a load")
	}
	if len(m.browserEntries) != 0 || m.browserEntriesPath != "" {
		t.Errorf("stale listing survived navigation: entries=%d path=%q", len(m.browserEntries), m.browserEntriesPath)
	}

	// Belt-and-braces: even if a caller leaves stale entries visible while a
	// load is in flight, actions must not operate on them.
	m.browserEntries = []library.Entry{
		{Kind: library.KindDir, Name: "Stale", Path: "/music/Stale"},
		audioEntry("stale.flac", "/music/stale.flac"),
	}
	m.browserEntriesPath = "/music"
	m.browserLoading = true
	m.browserSelected = 0

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	if cmd != nil {
		t.Errorf("Enter while loading returned command %T, want nil", cmd)
	}
	if len(m.browserStack) != 0 {
		t.Errorf("Enter while loading pushed %d stack entries", len(m.browserStack))
	}

	m, cmd = pressForCmd(t, m, runeKey('a'))
	if cmd != nil {
		t.Errorf("add while loading returned command %T, want nil", cmd)
	}
	if got := len(m.queue.Snapshot().Items); got != 0 {
		t.Errorf("queue length = %d after actions while loading, want 0", got)
	}
	if len(fp.played) != 0 {
		t.Errorf("player played %d items while loading, want 0", len(fp.played))
	}
}

func TestBrowserPreviewRunsInCommand(t *testing.T) {
	bp := newControlledPlayer()
	m := newBrowserModelWithPlayer(t, &testScanner{}, bp)
	m.browserEntries = []library.Entry{audioEntry("song.flac", "/music/song.flac")}

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	if cmd == nil {
		t.Fatal("Enter returned no preview command")
	}
	if bp.calls != 0 {
		t.Fatalf("Play called %d times inside Update, want 0", bp.calls)
	}

	result := make(chan tea.Msg, 16)
	runAsyncCmd(cmd, result)
	select {
	case <-bp.started:
	case <-time.After(time.Second):
		t.Fatal("preview command did not call Play")
	}
	close(bp.release)

	deadline := time.After(2 * time.Second)
	seenResult := false
	for !seenResult {
		select {
		case msg := <-result:
			if _, ok := msg.(transportResultMsg); ok {
				seenResult = true
			}
			next, follow := m.Update(msg)
			m = next.(*Model)
			if follow != nil {
				runAsyncCmd(follow, result)
			}
		case <-deadline:
			t.Fatal("preview command did not return")
		}
	}
	if bp.calls != 1 {
		t.Errorf("Play calls = %d, want 1", bp.calls)
	}
	if !m.previewActive {
		t.Error("previewActive = false, want true")
	}
	if m.statusIsError {
		t.Errorf("statusIsError = true after successful preview: %q", m.statusMsg)
	}
	if !strings.Contains(m.statusMsg, "previewing") {
		t.Errorf("statusMsg = %q, want previewing status", m.statusMsg)
	}
}

func TestBrowserDownMovesOneEntry(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserEntries = []library.Entry{
		audioEntry("one.flac", "/music/one.flac"),
		audioEntry("two.flac", "/music/two.flac"),
		audioEntry("three.flac", "/music/three.flac"),
	}

	m, _ = pressForCmd(t, m, specialKey(tea.KeyDown))
	if m.browserSelected != 1 {
		t.Fatalf("selected after one Down = %d, want 1", m.browserSelected)
	}
	m, _ = pressForCmd(t, m, specialKey(tea.KeyDown))
	if m.browserSelected != 2 {
		t.Errorf("selected after two Downs = %d, want 2", m.browserSelected)
	}
}

func TestBrowserSuccessfulLoadClearsErrorStatus(t *testing.T) {
	sc := &testScanner{dirErr: map[string]error{"/music": errors.New("read failed")}}
	m, _ := newBrowserModel(t, sc)
	m.browserEntries = []library.Entry{audioEntry("old.flac", "/music/old.flac")}
	m.browserEntriesPath = "/music"

	m, cmd := pressForCmd(t, m, runeKey('R'))
	m = applyBrowserCmd(t, m, cmd)
	if !m.statusIsError || !strings.Contains(m.statusMsg, "read failed") {
		t.Fatalf("status after failed rescan = %q (error=%v), want error", m.statusMsg, m.statusIsError)
	}

	delete(sc.dirErr, "/music")
	sc.dirs = map[string][]library.Entry{"/music": {audioEntry("new.flac", "/music/new.flac")}}
	m, cmd = pressForCmd(t, m, runeKey('R'))
	m = applyBrowserCmd(t, m, cmd)
	if m.statusIsError {
		t.Errorf("statusIsError = true after successful load: %q", m.statusMsg)
	}
	if strings.Contains(m.statusMsg, "read failed") {
		t.Errorf("stale error text survived recovery: %q", m.statusMsg)
	}
	if m.statusMsg != "ready" {
		t.Errorf("statusMsg = %q, want ready after recovery", m.statusMsg)
	}
}

func TestBrowserNavigationClearsFilter(t *testing.T) {
	sc := &testScanner{dirs: map[string][]library.Entry{
		"/music": {
			{Kind: library.KindDir, Name: "Album", Path: "/music/Album"},
			audioEntry("Alpha.flac", "/music/Alpha.flac"),
		},
		"/music/Album": {audioEntry("inside.flac", "/music/Album/inside.flac")},
	}}
	m, _ := newBrowserModel(t, sc)
	m.browserEntries = sc.dirs["/music"]
	m.browserEntriesPath = "/music"
	m.browserFilter = "Alb"
	m.browserSearch = "Alb"
	m.browserSelected = 0

	m, cmd := pressForCmd(t, m, specialKey(tea.KeyEnter))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserPath != "/music/Album" {
		t.Fatalf("path after descend = %q, want /music/Album", m.browserPath)
	}
	if m.browserFilter != "" || m.browserSearch != "" || m.browserSearching {
		t.Errorf("filter survived descend: filter=%q search=%q active=%v", m.browserFilter, m.browserSearch, m.browserSearching)
	}

	m.browserFilter = "inn"
	m.browserSearch = "inn"
	m, cmd = pressForCmd(t, m, specialKey(tea.KeyBackspace))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserPath != "/music" {
		t.Fatalf("path after back = %q, want /music", m.browserPath)
	}
	if m.browserFilter != "" || m.browserSearch != "" {
		t.Errorf("filter survived back: filter=%q search=%q", m.browserFilter, m.browserSearch)
	}

	// Rescan keeps the accepted filter.
	m.browserFilter = "Alb"
	m.browserSearch = "Alb"
	m, cmd = pressForCmd(t, m, runeKey('R'))
	m = applyBrowserCmd(t, m, cmd)
	if m.browserFilter != "Alb" || m.browserSearch != "Alb" {
		t.Errorf("filter lost on rescan: filter=%q search=%q", m.browserFilter, m.browserSearch)
	}
}
