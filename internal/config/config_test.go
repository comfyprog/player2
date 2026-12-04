package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// setHome points HOME at a fresh temp directory and clears XDG overrides so
// tests exercise the fallback layout.
func setHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	return home
}

func writeConfig(t *testing.T, dir, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create config dir: %v", err)
	}
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestDefault(t *testing.T) {
	cfg := Default()

	if cfg.StartDir != "~/Music" {
		t.Errorf("StartDir = %q, want %q", cfg.StartDir, "~/Music")
	}
	if cfg.ShowHidden {
		t.Error("ShowHidden = true, want false")
	}
	if cfg.FollowSymlinks {
		t.Error("FollowSymlinks = true, want false")
	}
	if !cfg.RestoreQueue {
		t.Error("RestoreQueue = false, want true")
	}
	if cfg.Volume != 70 {
		t.Errorf("Volume = %d, want 70", cfg.Volume)
	}
	if cfg.SampleRate != 48000 {
		t.Errorf("SampleRate = %d, want 48000", cfg.SampleRate)
	}
	if cfg.BufferSeconds != 2 {
		t.Errorf("BufferSeconds = %d, want 2", cfg.BufferSeconds)
	}
	if cfg.FFmpegBin != "ffmpeg" {
		t.Errorf("FFmpegBin = %q, want %q", cfg.FFmpegBin, "ffmpeg")
	}
	if cfg.FFprobeBin != "ffprobe" {
		t.Errorf("FFprobeBin = %q, want %q", cfg.FFprobeBin, "ffprobe")
	}
	if cfg.CueFallbackEncoding != "windows-1252" {
		t.Errorf("CueFallbackEncoding = %q, want %q", cfg.CueFallbackEncoding, "windows-1252")
	}
	if len(cfg.ExtraAudioExtensions) != 0 {
		t.Errorf("ExtraAudioExtensions = %v, want empty", cfg.ExtraAudioExtensions)
	}

	wantColors := Colors{Accent: "39", Dir: "33", Cue: "141", Playing: "46", Error: "196"}
	if cfg.Colors != wantColors {
		t.Errorf("Colors = %+v, want %+v", cfg.Colors, wantColors)
	}

	wantKeys := map[string][]string{
		"quit":           {"q", "ctrl+c"},
		"help":           {"?"},
		"switch_pane":    {"tab"},
		"tab_0":          {"alt+0"},
		"tab_1":          {"alt+1"},
		"tab_2":          {"alt+2"},
		"tab_3":          {"alt+3"},
		"tab_4":          {"alt+4"},
		"tab_5":          {"alt+5"},
		"tab_6":          {"alt+6"},
		"tab_7":          {"alt+7"},
		"tab_8":          {"alt+8"},
		"tab_9":          {"alt+9"},
		"toggle_zoom":    {"z"},
		"open":           {"enter"},
		"preview":        {"shift+enter"},
		"parent":         {"backspace"},
		"up":             {"up", "k"},
		"down":           {"down", "j"},
		"page_up":        {"pgup"},
		"page_down":      {"pgdown"},
		"first":          {"home"},
		"last":           {"end"},
		"add":            {"a"},
		"add_all":        {"A"},
		"remove":         {"d"},
		"move_up":        {"K"},
		"move_down":      {"J"},
		"pause":          {"space"},
		"stop":           {"x"},
		"next":           {"n"},
		"previous":       {"b"},
		"seek_back":      {"left"},
		"seek_forward":   {"right"},
		"volume_up":      {"+", "="},
		"volume_down":    {"-", "_"},
		"mute":           {"m"},
		"shuffle":        {"s"},
		"repeat":         {"r"},
		"search":         {"/"},
		"add_bookmark":   {"f"},
		"show_bookmarks": {"F"},
		"toggle_tags":    {"t"},
		"toggle_romaji":  {"ctrl+r"},
		"info":           {"i"},
		"save_playlist":  {"w"},
		"name_tab":       {"T"},
		"rescan":         {"R"},
		"clear":          {"c"},
		"goto_playing":   {"g"},
	}
	if !reflect.DeepEqual(cfg.Keys, wantKeys) {
		t.Errorf("Keys mismatch:\n got %#v\nwant %#v", cfg.Keys, wantKeys)
	}
}

func TestDefaultReturnsIndependentMaps(t *testing.T) {
	first := Default()
	first.Keys["quit"][0] = "changed"

	second := Default()
	if got := second.Keys["quit"][0]; got != "q" {
		t.Fatalf("Default shares key slice state: quit[0] = %q, want %q", got, "q")
	}
}

func TestLoadOverlaysFileOnDefaults(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), `
start_dir = "/music"
show_hidden = true
volume = 42
extra_audio_extensions = [".wma", ".ape"]

[colors]
accent = "99"

[keys]
pause = ["p"]
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StartDir != "/music" {
		t.Errorf("StartDir = %q, want /music", cfg.StartDir)
	}
	if !cfg.ShowHidden {
		t.Error("ShowHidden = false, want true")
	}
	if cfg.Volume != 42 {
		t.Errorf("Volume = %d, want 42", cfg.Volume)
	}
	if cfg.SampleRate != 48000 {
		t.Errorf("SampleRate = %d, want default 48000", cfg.SampleRate)
	}
	if cfg.FFprobeBin != "ffprobe" {
		t.Errorf("FFprobeBin = %q, want default ffprobe", cfg.FFprobeBin)
	}
	if !reflect.DeepEqual(cfg.ExtraAudioExtensions, []string{".wma", ".ape"}) {
		t.Errorf("ExtraAudioExtensions = %v", cfg.ExtraAudioExtensions)
	}
	if cfg.Colors.Accent != "99" {
		t.Errorf("Colors.Accent = %q, want 99", cfg.Colors.Accent)
	}
	if cfg.Colors.Dir != "33" {
		t.Errorf("Colors.Dir = %q, want default 33", cfg.Colors.Dir)
	}
	if !reflect.DeepEqual(cfg.Keys["pause"], []string{"p"}) {
		t.Errorf("Keys[pause] = %v, want [p]", cfg.Keys["pause"])
	}
	if !reflect.DeepEqual(cfg.Keys["quit"], []string{"q", "ctrl+c"}) {
		t.Errorf("Keys[quit] = %v, want defaults", cfg.Keys["quit"])
	}
	if !reflect.DeepEqual(cfg.Keys["next"], []string{"n"}) {
		t.Errorf("Keys[next] = %v, want defaults", cfg.Keys["next"])
	}
}

func TestLoadTabBindingOverride(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), `
[keys]
tab_3 = ["ctrl+alt+3"]
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(cfg.Keys["tab_3"], []string{"ctrl+alt+3"}) {
		t.Errorf("Keys[tab_3] = %v, want [ctrl+alt+3]", cfg.Keys["tab_3"])
	}
	if !reflect.DeepEqual(cfg.Keys["tab_4"], []string{"alt+4"}) {
		t.Errorf("Keys[tab_4] = %v, want default alt+4", cfg.Keys["tab_4"])
	}
}

func TestLoadMissingDefaultFileUsesDefaults(t *testing.T) {
	home := setHome(t)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Default()
	want.StartDir = filepath.Join(home, "Music")
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("missing default config:\n got %#v\nwant %#v", cfg, want)
	}
}

func TestExampleConfigCoversEveryOptionAndDefault(t *testing.T) {
	home := setHome(t)
	path := filepath.Join("..", "..", "config.example.toml")

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read example config: %v", err)
	}

	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse example config: %v", err)
	}
	requireTOMLFields(t, raw, reflect.TypeOf(Config{}), "")

	rawKeys, ok := raw["keys"].(map[string]any)
	if !ok {
		t.Fatalf("example config has no [keys] table")
	}
	for action := range keyActions {
		if _, ok := rawKeys[action]; !ok {
			t.Errorf("example config is missing key action %q", action)
		}
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	want := Default()
	want.StartDir = filepath.Join(home, "Music")
	if cfg.ExtraAudioExtensions == nil {
		cfg.ExtraAudioExtensions = []string{}
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("example config values differ from defaults:\n got %#v\nwant %#v", cfg, want)
	}
}

// requireTOMLFields verifies that every TOML-tagged field of typ is present in
// table, descending into embedded structs such as [colors].
func requireTOMLFields(t *testing.T, table map[string]any, typ reflect.Type, prefix string) {
	t.Helper()

	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name := strings.Split(field.Tag.Get("toml"), ",")[0]
		value, ok := table[name]
		if !ok {
			t.Errorf("example config is missing %s%s", prefix, name)
			continue
		}
		if field.Type.Kind() != reflect.Struct {
			continue
		}
		nested, ok := value.(map[string]any)
		if !ok {
			t.Errorf("example config %s%s is not a table", prefix, name)
			continue
		}
		requireTOMLFields(t, nested, field.Type, prefix+name+".")
	}
}

func TestLoadDefaultFileHonorsXDGConfigHome(t *testing.T) {
	setHome(t)
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	writeConfig(t, filepath.Join(configHome, "player2"), "volume = 11\n")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Volume != 11 {
		t.Errorf("Volume = %d, want 11 from %s", cfg.Volume, filepath.Join(configHome, "player2", "config.toml"))
	}
}

func TestLoadDefaultPathFromHomeConfig(t *testing.T) {
	home := setHome(t)
	writeConfig(t, filepath.Join(home, ".config", "player2"), "volume = 12\n")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Volume != 12 {
		t.Errorf("Volume = %d, want 12", cfg.Volume)
	}
}

func TestLoadExplicitMissingFileIsError(t *testing.T) {
	setHome(t)
	path := filepath.Join(t.TempDir(), "does-not-exist.toml")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for missing explicit config")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error does not wrap os.ErrNotExist: %v", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error does not mention path %q: %v", path, err)
	}
}

func TestLoadUnknownTopLevelKey(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), "volum = 50\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for unknown top-level key")
	}
	if !strings.Contains(err.Error(), "volum") {
		t.Errorf("error does not name unknown key: %v", err)
	}
}

func TestLoadBackgroundColor(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), "[colors]\nbackground = \"234\"\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Colors.Background != "234" {
		t.Errorf("Background = %q, want 234", cfg.Colors.Background)
	}
}

func TestLoadElementColors(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), `[colors]
header = "201"
pane_title = "202"
hints = "203"
progress = "204"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.Colors
	if got.Header != "201" || got.PaneTitle != "202" || got.Hints != "203" || got.Progress != "204" {
		t.Errorf("element colors = %+v, want header 201, pane_title 202, hints 203, progress 204", got)
	}
}

func TestLoadSelectionStatusTabColors(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), `[colors]
selection_bg = "235"
status = "250"
tab_name = "214"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.Colors
	if got.SelectionBackground != "235" || got.Status != "250" || got.TabName != "214" {
		t.Errorf("row colors = %+v, want selection_bg 235, status 250, tab_name 214", got)
	}
}

func TestLoadRemainingColors(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), `[colors]
foreground = "250"
dim = "240"
audio = "111"
playlist = "112"
invalid = "113"
focus = "114"
selection_fg = "115"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.Colors
	if got.Foreground != "250" || got.Dim != "240" || got.Audio != "111" ||
		got.Playlist != "112" || got.Invalid != "113" || got.Focus != "114" ||
		got.SelectionForeground != "115" {
		t.Errorf("remaining colors = %+v", got)
	}
}

func TestLoadUnknownColorKey(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), "[colors]\nbezel = \"1\"\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for unknown color key")
	}
	if !strings.Contains(err.Error(), "bezel") {
		t.Errorf("error does not name unknown color key: %v", err)
	}
}

func TestLoadUnknownKeyAction(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), "[keys]\nbogus_action = [\"z\"]\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for unknown key action")
	}
	if !strings.Contains(err.Error(), "bogus_action") {
		t.Errorf("error does not name unknown action: %v", err)
	}
}

func TestLoadExpandsTilde(t *testing.T) {
	home := setHome(t)
	path := writeConfig(t, t.TempDir(), `start_dir = "~/Music"`+"\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(home, "Music"); cfg.StartDir != want {
		t.Errorf("StartDir = %q, want %q", cfg.StartDir, want)
	}
}

func TestLoadExpandsEnvironmentVariables(t *testing.T) {
	setHome(t)
	t.Setenv("PLAYER2_TEST_MUSIC", "/srv/music")
	path := writeConfig(t, t.TempDir(), `start_dir = "${PLAYER2_TEST_MUSIC}/Albums"`+"\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := "/srv/music/Albums"; cfg.StartDir != want {
		t.Errorf("StartDir = %q, want %q", cfg.StartDir, want)
	}
}

func TestLoadValidation(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{"volume negative", "volume = -1\n", "volume"},
		{"volume too high", "volume = 101\n", "volume"},
		{"sample rate zero", "sample_rate = 0\n", "sample_rate"},
		{"sample rate negative", "sample_rate = -48000\n", "sample_rate"},
		{"buffer zero", "buffer_seconds = 0\n", "buffer_seconds"},
		{"buffer negative", "buffer_seconds = -1\n", "buffer_seconds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setHome(t)
			path := writeConfig(t, t.TempDir(), tt.content)
			_, err := Load(path)
			if err == nil {
				t.Fatalf("expected error for %s", tt.content)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error does not mention %q: %v", tt.wantErr, err)
			}
		})
	}
}

func TestLoadAllowsVolumeBoundaries(t *testing.T) {
	for _, volume := range []string{"0", "100"} {
		t.Run("volume "+volume, func(t *testing.T) {
			setHome(t)
			path := writeConfig(t, t.TempDir(), "volume = "+volume+"\n")
			if _, err := Load(path); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestLoadMalformedTOML(t *testing.T) {
	setHome(t)
	path := writeConfig(t, t.TempDir(), "volume = [\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for malformed TOML")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error does not mention config path: %v", err)
	}
}
