package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"player2/internal/library"
	"player2/internal/meta"
	"player2/internal/queue"
)

func TestToggleRomajiFlipsGlobalStateAndStatus(t *testing.T) {
	m, _ := newPlaylistModel(t, nil)

	if m.romanizeTags {
		t.Fatal("romanizeTags = true at startup")
	}
	if status := ansi.Strip(m.statusLine()); strings.Contains(status, "[ROMAJI]") {
		t.Fatalf("status line = %q before toggle, want no [ROMAJI]", status)
	}

	m = press(t, m, ctrlKey('r'))
	if !m.romanizeTags {
		t.Fatal("romanizeTags = false after ctrl+r")
	}
	if status := ansi.Strip(m.statusLine()); !strings.Contains(status, "[ROMAJI]") {
		t.Errorf("status line = %q after toggle, want [ROMAJI]", status)
	}

	m = press(t, m, specialKey(tea.KeyTab))
	if m.focus != PaneBrowser {
		t.Fatalf("focus = %v, want browser", m.focus)
	}
	m = press(t, m, ctrlKey('r'))
	if m.romanizeTags {
		t.Fatal("romanizeTags = true after second ctrl+r")
	}
	if status := ansi.Strip(m.statusLine()); strings.Contains(status, "[ROMAJI]") {
		t.Errorf("status line = %q after second toggle, want no [ROMAJI]", status)
	}
}

func TestPlaylistRowRomanizesTagText(t *testing.T) {
	m, _ := newPlaylistModel(t, nil)
	m.romanizeTags = true
	m.queue.Append(queue.Item{
		Title:    "夜に駆ける",
		Artist:   "ヨルシカ",
		TrackNo:  1,
		Duration: time.Minute,
	})
	m.queue.SetCurrent(0)

	plain := playlistPlain(m)
	if !strings.Contains(plain, "01. 夜ni駆keru — yorushika") {
		t.Errorf("playlist = %q, want romanized title and artist", plain)
	}
}

func TestPlaylistRowLeavesFilenameFallbackOriginal(t *testing.T) {
	m, _ := newPlaylistModel(t, nil)
	m.romanizeTags = true
	m.queue.Append(queue.Item{
		Path:     "/music/ヨルシカ.flac",
		Duration: time.Minute,
	})
	m.queue.SetCurrent(0)

	plain := playlistPlain(m)
	if !strings.Contains(plain, "ヨルシカ") {
		t.Errorf("playlist = %q, want filename fallback", plain)
	}
	if strings.Contains(plain, "yorushika") {
		t.Errorf("playlist = %q, romanized a filename fallback", plain)
	}
}

func TestNowPlayingLabelRomanizesTagText(t *testing.T) {
	m := newTestModel(t, nil)
	m.romanizeTags = true
	m.queue.Append(queue.Item{Title: "夜に駆ける", Artist: "ヨルシカ"})
	m.queue.SetCurrent(0)

	if got, want := m.nowPlayingLabel(), "夜ni駆keru — yorushika"; got != want {
		t.Errorf("nowPlayingLabel() = %q, want %q", got, want)
	}
}

func TestNowPlayingLabelLeavesFilenameFallbackOriginal(t *testing.T) {
	m := newTestModel(t, nil)
	m.romanizeTags = true
	m.queue.Append(queue.Item{Path: "/music/ヨルシカ.flac"})
	m.queue.SetCurrent(0)

	if got := m.nowPlayingLabel(); !strings.Contains(got, "ヨルシカ") || strings.Contains(got, "yorushika") {
		t.Errorf("nowPlayingLabel() = %q, want original filename fallback", got)
	}
}

func TestInfoWindowKeepsOriginalTags(t *testing.T) {
	m := newTestModel(t, nil)
	m.romanizeTags = true
	m.info = infoState{
		open: true,
		path: "/music/track.flac",
		info: meta.Info{Tags: map[string]string{"title": "夜に駆ける"}},
	}

	plain := strings.Join(m.infoContentLines(80), "\n")
	if !strings.Contains(plain, "夜に駆ける") {
		t.Errorf("info window = %q, want original tag value", plain)
	}
	if strings.Contains(plain, "夜ni駆keru") {
		t.Errorf("info window = %q, romanized its tags", plain)
	}
}

func TestBrowserTagRowsRomanizeMetadata(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserShowTags = true
	m.romanizeTags = true
	entry := audioEntry("track01.mp3", "/music/track01.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserMeta = map[string]meta.Info{
		entry.Path: {
			TrackNo:  1,
			Title:    "夜に駆ける",
			Album:    "ヨルシカ",
			Artist:   "バンド",
			Duration: time.Minute,
		},
	}

	row := strings.TrimRight(ansi.Strip(m.browserLines(60, 2)[1]), " ")
	if !strings.Contains(row, "夜ni駆keru — yorushika — bando") {
		t.Errorf("tag row = %q, want romanized metadata", row)
	}
}

func TestBrowserTagRowsLeaveFilenameModeAndFallbackOriginal(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.romanizeTags = true
	entry := audioEntry("ヨルシカ.mp3", "/music/ヨルシカ.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserMeta = map[string]meta.Info{
		entry.Path: {TrackNo: 1, Duration: time.Minute},
	}

	row := strings.TrimRight(ansi.Strip(m.browserLines(60, 2)[1]), " ")
	if !strings.Contains(row, "ヨルシカ.mp3") || strings.Contains(row, "yorushika") {
		t.Errorf("filename-mode row = %q, want original filename", row)
	}

	m.browserShowTags = true
	row = strings.TrimRight(ansi.Strip(m.browserLines(60, 2)[1]), " ")
	if !strings.Contains(row, "ヨルシカ") || strings.Contains(row, "yorushika") {
		t.Errorf("fallback tag row = %q, want original filename fallback", row)
	}
}

func TestBrowserCueTrackRowsRomanizeMetadata(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.romanizeTags = true
	entry := library.Entry{
		Kind:     library.KindCueTrack,
		Name:     "01. 夜に駆ける — ヨルシカ",
		Path:     "/music/album.flac",
		CuePath:  "/music/album.cue",
		TrackNo:  1,
		Duration: time.Minute,
		Meta: meta.Info{
			Title:    "夜に駆ける",
			Artist:   "ヨルシカ",
			TrackNo:  1,
			Duration: time.Minute,
		},
	}
	m.browserEntries = []library.Entry{entry}

	row := strings.TrimRight(ansi.Strip(m.browserLines(60, 2)[1]), " ")
	if !strings.Contains(row, "01. 夜ni駆keru — yorushika") {
		t.Errorf("CUE row = %q, want romanized sheet metadata", row)
	}
}

func TestPlaylistFilterMatchesOriginalAndRomanizedTags(t *testing.T) {
	m, _ := newPlaylistModel(t, nil)
	m.romanizeTags = true
	m.queue.Append(queue.Item{Title: "夜に駆ける", Artist: "ヨルシカ"})

	for _, filter := range []string{"ヨルシカ", "yorushika"} {
		m.playlistFilter = filter
		if got := len(m.playlistVisibleItems()); got != 1 {
			t.Errorf("visible items for %q = %d, want 1", filter, got)
		}
	}
}

func TestBrowserFilterMatchesOriginalAndRomanizedTags(t *testing.T) {
	m, _ := newBrowserModel(t, &testScanner{})
	m.browserShowTags = true
	m.romanizeTags = true
	entry := audioEntry("track01.mp3", "/music/track01.mp3")
	m.browserEntries = []library.Entry{entry}
	m.browserMeta = map[string]meta.Info{
		entry.Path: {Title: "夜に駆ける", Artist: "ヨルシカ"},
	}

	for _, filter := range []string{"ヨルシカ", "yorushika"} {
		m.browserFilter = filter
		if got := len(m.browserVisibleEntries()); got != 1 {
			t.Errorf("visible entries for %q = %d, want 1", filter, got)
		}
	}
}
